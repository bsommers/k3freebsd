package alpha_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/provisioner"
	"github.com/bsommers/k3freebsd/pkg/vk"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	statsv1alpha1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

type alphaBackend struct {
	pvcs  map[string]string
	specs map[string]contracts.PodSandboxSpec
	pods  map[string]*contracts.PodSandboxStatus
}

func newAlphaBackend() *alphaBackend {
	return &alphaBackend{
		pvcs:  make(map[string]string),
		specs: make(map[string]contracts.PodSandboxSpec),
		pods:  make(map[string]*contracts.PodSandboxStatus),
	}
}

func (a *alphaBackend) ProvisionPVC(_ context.Context, pvcUID string, _ int64) (string, error) {
	p := "/var/db/k3freebsd/zfs/pvcs/" + pvcUID
	a.pvcs[pvcUID] = p
	return p, nil
}

func (a *alphaBackend) DeletePVC(_ context.Context, pvcUID string) error {
	delete(a.pvcs, pvcUID)
	return nil
}

func (a *alphaBackend) Preflight(context.Context) error { return nil }

func (a *alphaBackend) CreatePod(_ context.Context, spec contracts.PodSandboxSpec) (*contracts.PodSandboxStatus, error) {
	a.specs[spec.PodUID] = spec
	st := &contracts.PodSandboxStatus{
		PodUID:    spec.PodUID,
		Namespace: spec.Namespace,
		Name:      spec.Name,
		Phase:     contracts.PodRunning,
		PodIP:     netip.MustParseAddr("10.42.0.15"),
		HostIP:    netip.MustParseAddr("192.168.122.50"),
		StartedAt: time.Unix(1700000000, 0),
		ContainerStatuses: []contracts.ContainerStatus{{
			Name:        spec.Containers[0].Name,
			ContainerID: "jail-" + spec.PodUID,
			Image:       spec.Containers[0].Image,
			State:       contracts.ContainerRunning,
			Ready:       true,
			StartedAt:   time.Unix(1700000000, 0),
		}},
	}
	a.pods[spec.PodUID] = st
	return st, nil
}

func (a *alphaBackend) DeletePod(_ context.Context, podUID string, _ time.Duration) error {
	delete(a.pods, podUID)
	delete(a.specs, podUID)
	return nil
}

func (a *alphaBackend) GetPodStatus(_ context.Context, podUID string) (*contracts.PodSandboxStatus, error) {
	st, ok := a.pods[podUID]
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod not found", nil)
	}
	return st, nil
}

func (a *alphaBackend) ListPods(context.Context) ([]*contracts.PodSandboxStatus, error) {
	out := make([]*contracts.PodSandboxStatus, 0, len(a.pods))
	for _, p := range a.pods {
		out = append(out, p)
	}
	return out, nil
}

func (a *alphaBackend) GetContainerLogs(context.Context, contracts.LogOptions) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewBufferString("ready on freebsd\n")), nil
}

func (a *alphaBackend) ExecInContainer(_ context.Context, opts contracts.ExecOptions) (int32, error) {
	if opts.Stdout != nil {
		_, _ = io.WriteString(opts.Stdout, "ok\n")
	}
	return 0, nil
}

func (a *alphaBackend) DialPodPort(context.Context, string, uint16) (io.ReadWriteCloser, error) {
	return nil, contracts.NewError(contracts.ErrNotFound, "not listening", nil)
}

func (a *alphaBackend) CollectStats(context.Context) (*contracts.NodeStats, error) {
	var podStats []contracts.PodStats
	for _, p := range a.pods {
		podStats = append(podStats, contracts.PodStats{
			PodUID:    p.PodUID,
			Namespace: p.Namespace,
			Name:      p.Name,
			StartTime: p.StartedAt,
			Containers: []contracts.ContainerStats{{
				Name:              p.ContainerStatuses[0].Name,
				StartTime:         p.StartedAt,
				UsageNanoCores:    50_000_000,
				UsageCoreNanoSecs: 1_500_000_000,
				WorkingSetBytes:   67108864,
			}},
		})
	}
	return &contracts.NodeStats{
		NodeName:          "freebsd-dev",
		StartTime:         time.Unix(1700000000, 0),
		UsageNanoCores:    50_000_000,
		UsageCoreNanoSecs: 1_500_000_000,
		WorkingSetBytes:   67108864,
		Pods:              podStats,
	}, nil
}

func TestAlphaTrackDProvisionerToVKProviderContract(t *testing.T) {
	ctx := context.Background()
	backend := newAlphaBackend()
	kclient := fake.NewClientset(
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "web-cfg"},
			Data:       map[string]string{"index.html": "<h1>k3freebsd</h1>"},
		},
	)

	// 1. Dynamically provision a ZFS PVC via pkg/provisioner
	pvcCtrl := provisioner.NewController(kclient, backend, "freebsd-dev")
	if err := pvcCtrl.EnsureStorageClass(ctx); err != nil {
		t.Fatalf("EnsureStorageClass: %v", err)
	}
	sc := provisioner.DefaultStorageClassName
	_, err := kclient.CoreV1().PersistentVolumeClaims("default").Create(ctx, &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("alpha-pvc-1"),
			Namespace: "default",
			Name:      "web-storage",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &sc,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("1Gi"),
				},
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := pvcCtrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce: %v", err)
	}

	// 2. Schedule a FreeBSD pod mounting both ConfigMap and dynamically provisioned ZFS PVC
	prov := vk.NewProvider(vk.Config{
		NodeName:      "freebsd-dev",
		NodeIP:        netip.MustParseAddr("192.168.122.50"),
		ClusterDNS:    netip.MustParseAddr("10.43.0.10"),
		ClusterDomain: "cluster.local",
		KubeClient:    kclient,
	}, backend, nil)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("alpha-pod-1"),
			Namespace: "default",
			Name:      "web",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "httpd",
				Image: "ghcr.io/dfr/freebsd-nginx:latest",
				VolumeMounts: []corev1.VolumeMount{
					{Name: "html", MountPath: "/usr/local/www/nginx", ReadOnly: true},
					{Name: "data", MountPath: "/var/db/web"},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "html", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "web-cfg"}}}},
				{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "web-storage"}}},
			},
		},
	}

	if err := prov.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	sandboxSpec := backend.specs["alpha-pod-1"]
	if len(sandboxSpec.Volumes) != 2 {
		t.Fatalf("expected 2 resolved volumes, got %+v", sandboxSpec.Volumes)
	}
	if sandboxSpec.Volumes[1].Kind != contracts.VolumeZFSLocalPVC || sandboxSpec.Volumes[1].HostSourcePath != "/var/db/k3freebsd/zfs/pvcs/alpha-pvc-1" {
		t.Fatalf("unexpected resolved ZFS PVC volume: %+v", sandboxSpec.Volumes[1])
	}

	// 3. Query Kubelet /stats/summary & /runningpods/ endpoints
	srv := httptest.NewServer(prov.NewMux())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/stats/summary")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var summary statsv1alpha1.Summary
	if err := json.NewDecoder(resp.Body).Decode(&summary); err != nil {
		t.Fatal(err)
	}
	if len(summary.Pods) != 1 || summary.Pods[0].PodRef.UID != "alpha-pod-1" {
		t.Fatalf("unexpected stats summary pods: %+v", summary.Pods)
	}
}
