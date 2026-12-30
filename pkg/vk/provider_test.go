package vk_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/vk"
	vkerrdefs "github.com/virtual-kubelet/virtual-kubelet/errdefs"
	vkapi "github.com/virtual-kubelet/virtual-kubelet/node/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	statsv1alpha1 "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

type memRuntime struct {
	mu           sync.Mutex
	pods         map[string]*contracts.PodSandboxStatus
	specs        map[string]contracts.PodSandboxSpec
	lastExecOpts contracts.ExecOptions
	lastResize   contracts.TerminalSize
	portListener net.Conn
}

func newMemRuntime() *memRuntime {
	return &memRuntime{
		pods:  make(map[string]*contracts.PodSandboxStatus),
		specs: make(map[string]contracts.PodSandboxSpec),
	}
}

func (m *memRuntime) Preflight(context.Context) error { return nil }

func (m *memRuntime) CreatePod(_ context.Context, spec contracts.PodSandboxSpec) (*contracts.PodSandboxStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.specs[spec.PodUID] = spec
	st := &contracts.PodSandboxStatus{
		PodUID:    spec.PodUID,
		Namespace: spec.Namespace,
		Name:      spec.Name,
		Phase:     contracts.PodRunning,
		PodIP:     netip.MustParseAddr("10.42.0.20"),
		HostIP:    netip.MustParseAddr("192.168.122.50"),
		StartedAt: time.Now(),
		ContainerStatuses: []contracts.ContainerStatus{{
			Name:        spec.Containers[0].Name,
			ContainerID: "ctr-1",
			Image:       spec.Containers[0].Image,
			State:       contracts.ContainerRunning,
			Ready:       true,
			StartedAt:   time.Now(),
		}},
	}
	m.pods[spec.PodUID] = st
	return st, nil
}

func (m *memRuntime) DeletePod(_ context.Context, uid string, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.pods, uid)
	delete(m.specs, uid)
	return nil
}

func (m *memRuntime) GetPodStatus(_ context.Context, uid string) (*contracts.PodSandboxStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.pods[uid]
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "missing", nil)
	}
	return st, nil
}

func (m *memRuntime) ListPods(context.Context) ([]*contracts.PodSandboxStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*contracts.PodSandboxStatus
	for _, v := range m.pods {
		out = append(out, v)
	}
	return out, nil
}

func (m *memRuntime) GetContainerLogs(context.Context, contracts.LogOptions) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewBufferString("hello from jail\n")), nil
}

func (m *memRuntime) ExecInContainer(_ context.Context, opts contracts.ExecOptions) (int32, error) {
	var resized contracts.TerminalSize
	if opts.Resize != nil {
		select {
		case sz, ok := <-opts.Resize:
			if ok {
				resized = sz
			}
		case <-time.After(100 * time.Millisecond):
		}
	}
	m.mu.Lock()
	m.lastExecOpts = opts
	m.lastResize = resized
	m.mu.Unlock()
	if opts.Stdout != nil {
		_, _ = io.WriteString(opts.Stdout, "FreeBSD 15.1-RELEASE\n")
	}
	return 0, nil
}

func (m *memRuntime) DialPodPort(_ context.Context, _ string, _ uint16) (io.ReadWriteCloser, error) {
	m.mu.Lock()
	conn := m.portListener
	m.mu.Unlock()
	if conn == nil {
		return nil, contracts.NewError(contracts.ErrNotFound, "closed", nil)
	}
	return conn, nil
}

func (m *memRuntime) CollectStats(context.Context) (*contracts.NodeStats, error) {
	return &contracts.NodeStats{
		NodeName:          "freebsd-dev",
		StartTime:         time.Unix(1700000000, 0),
		UsageNanoCores:    150_000_000,
		UsageCoreNanoSecs: 9_000_000_000,
		WorkingSetBytes:   268435456,
		AvailableMemBytes: 16_000_000_000,
		FsAvailableBytes:  30_000_000_000,
		FsCapacityBytes:   40_000_000_000,
		FsUsedBytes:       10_000_000_000,
		Pods: []contracts.PodStats{{
			PodUID:            "uid-1",
			Namespace:         "default",
			Name:              "nginx",
			StartTime:         time.Unix(1700000100, 0),
			EphemeralUsedByte: 4096,
			EphemeralCapByte:  1048576,
			RxBytes:           2048,
			TxBytes:           1024,
			Containers: []contracts.ContainerStats{{
				Name:              "nginx",
				StartTime:         time.Unix(1700000100, 0),
				UsageNanoCores:    150_000_000,
				UsageCoreNanoSecs: 9_000_000_000,
				WorkingSetBytes:   268435456,
				RSSBytes:          134217728,
				RootfsUsedBytes:   8192,
				RootfsCapBytes:    1048576,
				LogsUsedBytes:     512,
			}},
		}},
	}, nil
}

type fakeAttachIO struct {
	stdin  io.Reader
	stdout *nopWriteCloser
	stderr *nopWriteCloser
	tty    bool
	resize chan vkapi.TermSize
}

type nopWriteCloser struct {
	bytes.Buffer
}

func (n *nopWriteCloser) Close() error { return nil }

func (f *fakeAttachIO) Stdin() io.Reader              { return f.stdin }
func (f *fakeAttachIO) Stdout() io.WriteCloser        { return f.stdout }
func (f *fakeAttachIO) Stderr() io.WriteCloser        { return f.stderr }
func (f *fakeAttachIO) TTY() bool                     { return f.tty }
func (f *fakeAttachIO) Resize() <-chan vkapi.TermSize { return f.resize }

func TestProviderPodLifecycleLogsExecAndStatsSummary(t *testing.T) {
	rt := newMemRuntime()
	prov := vk.NewProvider(vk.Config{
		NodeName:      "freebsd-dev",
		NodeIP:        netip.MustParseAddr("192.168.122.50"),
		ClusterDNS:    netip.MustParseAddr("10.43.0.10"),
		ClusterDomain: "cluster.local",
		CPUCapacity:   "8",
		MemCapacity:   "16Gi",
		StorageCap:    "64Gi",
	}, rt, nil)

	var notified []*corev1.Pod
	prov.NotifyPods(context.Background(), func(p *corev1.Pod) {
		notified = append(notified, p)
	})
	if err := prov.Ping(context.Background()); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	node := &corev1.Node{}
	prov.ConfigureNode(context.Background(), node)
	if node.Status.NodeInfo.OperatingSystem != "freebsd" {
		t.Fatalf("expected OS=freebsd, got %s", node.Status.NodeInfo.OperatingSystem)
	}
	if node.Labels["kubernetes.io/os"] != "freebsd" || node.Labels["kubernetes.io/arch"] != "amd64" {
		t.Fatalf("unexpected node labels: %+v", node.Labels)
	}
	for _, resName := range []corev1.ResourceName{
		corev1.ResourceCPU,
		corev1.ResourceMemory,
		corev1.ResourcePods,
		corev1.ResourceEphemeralStorage,
	} {
		capQty := node.Status.Capacity[resName]
		allocQty := node.Status.Allocatable[resName]
		if capQty.IsZero() || allocQty.IsZero() {
			t.Fatalf("expected non-zero capacity/allocatable for %s, got cap=%v alloc=%v", resName, capQty, allocQty)
		}
	}
	readyFound := false
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
			readyFound = true
		}
	}
	if !readyFound {
		t.Fatalf("expected NodeReady=True in %+v", node.Status.Conditions)
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("uid-1"),
			Namespace: "default",
			Name:      "nginx",
			Labels:    map[string]string{"app": "nginx"},
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:  "nginx",
				Image: "ghcr.io/dfr/freebsd-nginx:latest",
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("500m"),
						corev1.ResourceMemory:           resource.MustParse("256Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("1Gi"),
					},
				},
			}},
		},
	}

	if err := prov.CreatePod(context.Background(), pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	if err := prov.UpdatePod(context.Background(), pod); err != nil {
		t.Fatalf("UpdatePod: %v", err)
	}
	k8sStatus, err := prov.GetPodStatus(context.Background(), "default", "nginx")
	if err != nil || k8sStatus.Phase != corev1.PodRunning || k8sStatus.PodIP != "10.42.0.20" {
		t.Fatalf("unexpected GetPodStatus: %+v err=%v", k8sStatus, err)
	}

	pods, err := prov.GetPods(context.Background())
	if err != nil || len(pods) != 1 {
		t.Fatalf("unexpected GetPods: len=%d err=%v", len(pods), err)
	}

	rc, err := prov.GetContainerLogs(context.Background(), "default", "nginx", "nginx", contracts.LogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	logBytes, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(logBytes) != "hello from jail\n" {
		t.Fatalf("unexpected logs: %q", string(logBytes))
	}

	// Verify RunInContainer & AttachToContainer with PTY resize
	resizeCh := make(chan vkapi.TermSize, 1)
	resizeCh <- vkapi.TermSize{Width: 120, Height: 40}
	close(resizeCh)
	attach := &fakeAttachIO{
		stdin:  strings.NewReader(""),
		stdout: &nopWriteCloser{},
		stderr: &nopWriteCloser{},
		tty:    true,
		resize: resizeCh,
	}
	if err := prov.PodHandlerConfig().RunInContainer(context.Background(), "default", "nginx", "nginx", []string{"uname", "-sr"}, attach); err != nil {
		t.Fatalf("RunInContainer via PodHandlerConfig: %v", err)
	}
	if attach.stdout.String() != "FreeBSD 15.1-RELEASE\n" {
		t.Fatalf("unexpected exec stdout: %q", attach.stdout.String())
	}
	if rt.lastResize.Width != 120 || rt.lastResize.Height != 40 {
		t.Fatalf("expected resize 120x40, got %+v", rt.lastResize)
	}

	// Verify PortForward bidirectional proxy
	clientSide, podSide := net.Pipe()
	clientBackend, serverSide := net.Pipe()
	rt.portListener = podSide
	errCh := make(chan error, 1)
	go func() {
		errCh <- prov.PortForward(context.Background(), "default", "nginx", 80, serverSide)
	}()
	go func() {
		buf := make([]byte, 4)
		_, _ = io.ReadFull(clientSide, buf)
		_, _ = clientSide.Write([]byte("PONG"))
		_ = clientSide.Close()
	}()
	if _, err := clientBackend.Write([]byte("PING")); err != nil {
		t.Fatalf("portforward write: %v", err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(clientBackend, reply); err != nil {
		t.Fatalf("portforward read: %v", err)
	}
	_ = clientBackend.Close()
	if string(reply) != "PONG" {
		t.Fatalf("expected PONG, got %q", string(reply))
	}
	if pfErr := <-errCh; pfErr != nil {
		t.Fatalf("PortForward returned error: %v", pfErr)
	}

	// Verify /stats/summary & /containerLogs via full Kubelet HTTP mux
	mux := prov.NewMux()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/stats/summary", nil)
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("stats status %d: %s", rec.Code, rec.Body.String())
	}
	var summary statsv1alpha1.Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatalf("unmarshal statsv1alpha1.Summary: %v", err)
	}
	if summary.Node.NodeName != "freebsd-dev" || len(summary.Pods) != 1 {
		t.Fatalf("unexpected stats summary: %+v", summary)
	}
	if summary.Pods[0].CPU == nil || *summary.Pods[0].CPU.UsageNanoCores != 150_000_000 {
		t.Fatalf("unexpected pod CPU stats: %+v", summary.Pods[0].CPU)
	}

	logRec := httptest.NewRecorder()
	logReq := httptest.NewRequest(http.MethodGet, "/containerLogs/default/nginx/nginx?tailLines=10", nil)
	mux.ServeHTTP(logRec, logReq)
	if logRec.Code != http.StatusOK || logRec.Body.String() != "hello from jail\n" {
		t.Fatalf("unexpected /containerLogs HTTP response: code=%d body=%q", logRec.Code, logRec.Body.String())
	}

	// Verify DeletePod and virtual-kubelet errdefs.IsNotFound + contracts.HasCode
	if err := prov.DeletePod(context.Background(), pod); err != nil {
		t.Fatalf("DeletePod: %v", err)
	}
	if len(notified) < 2 {
		t.Fatalf("expected create + delete pod notifications, got %d", len(notified))
	}
	_, err = prov.GetPod(context.Background(), "default", "nginx")
	if !contracts.HasCode(err, contracts.ErrNotFound) || !vkerrdefs.IsNotFound(err) {
		t.Fatalf("expected dual NotFound error, got %T: %v", err, err)
	}
}

func TestTranslatePodWithK8sVolumesAndPullSecrets(t *testing.T) {
	ctx := context.Background()
	authB64 := base64.StdEncoding.EncodeToString([]byte("bsduser:bsdpass"))
	dockerCfg := `{"auths":{"ghcr.io":{"auth":"` + authB64 + `"}}}`

	kclient := fake.NewClientset(
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "app-cfg"},
			Data:       map[string]string{"nginx.conf": "worker_processes 1;"},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "app-sec"},
			Data:       map[string][]byte{"tls.key": []byte("PRIVATE")},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "reg-cred"},
			Type:       corev1.SecretTypeDockerConfigJson,
			Data:       map[string][]byte{corev1.DockerConfigJsonKey: []byte(dockerCfg)},
		},
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: "pvc-vol-1"},
			Spec: corev1.PersistentVolumeSpec{
				Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("4Gi")},
				PersistentVolumeSource: corev1.PersistentVolumeSource{
					Local: &corev1.LocalVolumeSource{Path: "/var/db/k3freebsd/zfs/pvcs/vol-1"},
				},
			},
		},
		&corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "data-pvc"},
			Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "pvc-vol-1"},
		},
	)

	rtClass := "linux"
	uid := int64(1000)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("pod-99"),
			Namespace: "app",
			Name:      "api",
			Labels:    map[string]string{"tier": "backend"},
		},
		Spec: corev1.PodSpec{
			RuntimeClassName: &rtClass,
			ImagePullSecrets: []corev1.LocalObjectReference{{Name: "reg-cred"}},
			SecurityContext:  &corev1.PodSecurityContext{RunAsUser: &uid},
			InitContainers: []corev1.Container{{
				Name:    "migrate",
				Image:   "ghcr.io/dfr/migrate:1",
				Command: []string{"/bin/migrate"},
			}},
			Containers: []corev1.Container{{
				Name:  "api",
				Image: "ghcr.io/dfr/api:1",
				Env: []corev1.EnvVar{
					{Name: "STATIC_ENV", Value: "prod"},
					{
						Name: "POD_NAME",
						ValueFrom: &corev1.EnvVarSource{
							FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"},
						},
					},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: "cfg", MountPath: "/etc/nginx", ReadOnly: true},
					{Name: "sec", MountPath: "/etc/tls", ReadOnly: true},
					{Name: "data", MountPath: "/var/lib/data"},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "cfg", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{LocalObjectReference: corev1.LocalObjectReference{Name: "app-cfg"}}}},
				{Name: "sec", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "app-sec"}}},
				{Name: "data", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data-pvc"}}},
				{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}}},
				{Name: "downward", VolumeSource: corev1.VolumeSource{DownwardAPI: &corev1.DownwardAPIVolumeSource{
					Items: []corev1.DownwardAPIVolumeFile{{
						Path:     "labels",
						FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels"},
					}},
				}}},
			},
		},
	}

	rt := newMemRuntime()
	prov := vk.NewProvider(vk.Config{
		NodeName:   "freebsd-dev",
		ClusterDNS: netip.MustParseAddr("10.43.0.10"),
		KubeClient: kclient,
	}, rt, nil)

	if err := prov.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}

	spec := rt.specs["pod-99"]
	if spec.RuntimeClass != contracts.RuntimeClassLinux {
		t.Fatalf("expected RuntimeClassLinux, got %s", spec.RuntimeClass)
	}
	if len(spec.InitContainers) != 1 || spec.Containers[0].Env["POD_NAME"] != "api" {
		t.Fatalf("unexpected containers/env: %+v", spec)
	}
	if spec.Containers[0].UID == nil || *spec.Containers[0].UID != 1000 {
		t.Fatalf("expected UID 1000, got %v", spec.Containers[0].UID)
	}
	if len(spec.PullSecrets) != 1 || spec.PullSecrets[0].Username != "bsduser" || spec.PullSecrets[0].Password != "bsdpass" {
		t.Fatalf("unexpected pull secrets: %+v", spec.PullSecrets)
	}
	if len(spec.Volumes) != 5 {
		t.Fatalf("expected 5 volumes, got %d", len(spec.Volumes))
	}
}

func TestProjectedHostPathAndEdgeCases(t *testing.T) {
	ctx := context.Background()
	optTrue := true
	mode := int32(0o440)
	kclient := fake.NewClientset(
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "proj-cm"},
			Data:       map[string]string{"a": "1"},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "proj-sec"},
			StringData: map[string]string{"b": "2"},
			Data:       map[string][]byte{"b": []byte("2")},
		},
	)

	gid := int64(2000)
	sizeLim := resource.MustParse("64Mi")
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			UID:         types.UID("pod-proj"),
			Namespace:   "default",
			Name:        "proj",
			Labels:      map[string]string{"env": "dev", "role": "web"},
			Annotations: map[string]string{"note": "alpha"},
		},
		Spec: corev1.PodSpec{
			NodeName:           "freebsd-dev",
			ServiceAccountName: "default",
			DNSConfig: &corev1.PodDNSConfig{
				Nameservers: []string{"1.1.1.1"},
				Searches:    []string{"extra.local"},
			},
			Containers: []corev1.Container{{
				Name:  "c1",
				Image: "ghcr.io/dfr/freebsd-runtime:15.1",
				SecurityContext: &corev1.SecurityContext{
					RunAsGroup: &gid,
				},
				Env: []corev1.EnvVar{
					{Name: "NS", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.namespace"}}},
					{Name: "UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"}}},
					{Name: "NODE", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.nodeName"}}},
					{Name: "SA", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "spec.serviceAccountName"}}},
					{Name: "LBL", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.labels['env']"}}},
					{Name: "ANN", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations['note']"}}},
				},
			}},
			Volumes: []corev1.Volume{
				{Name: "hp", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/log"}}},
				{Name: "ed", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{SizeLimit: &sizeLim}}},
				{Name: "opt-cm", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{Name: "missing-cm"},
					Optional:             &optTrue,
				}}},
				{Name: "opt-sec", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName: "missing-sec",
					Optional:   &optTrue,
				}}},
				{Name: "proj", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
					DefaultMode: &mode,
					Sources: []corev1.VolumeProjection{
						{ConfigMap: &corev1.ConfigMapProjection{
							LocalObjectReference: corev1.LocalObjectReference{Name: "proj-cm"},
							Items:                []corev1.KeyToPath{{Key: "a", Path: "cm/a", Mode: &mode}},
						}},
						{Secret: &corev1.SecretProjection{
							LocalObjectReference: corev1.LocalObjectReference{Name: "proj-sec"},
						}},
						{DownwardAPI: &corev1.DownwardAPIProjection{
							Items: []corev1.DownwardAPIVolumeFile{{
								Path:     "annotations",
								FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.annotations"},
							}},
						}},
					},
				}}},
			},
		},
	}

	rt := newMemRuntime()
	prov := vk.NewProvider(vk.Config{KubeClient: kclient}, rt, nil)
	prov.NotifyNodeStatus(ctx, func(*corev1.Node) {})

	if err := prov.CreatePod(ctx, pod); err != nil {
		t.Fatalf("CreatePod: %v", err)
	}
	spec := rt.specs["pod-proj"]
	if len(spec.Volumes) != 5 || spec.Containers[0].Env["LBL"] != "dev" || spec.Containers[0].Env["ANN"] != "alpha" {
		t.Fatalf("unexpected translated spec: %+v", spec)
	}

	// Direct ServeStatsSummaryHTTP and AttachToContainer checks
	rec := httptest.NewRecorder()
	prov.ServeStatsSummaryHTTP(rec, httptest.NewRequest(http.MethodGet, "/stats/summary", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("ServeStatsSummaryHTTP status=%d", rec.Code)
	}
	if _, err := vk.BuildStatsSummary(nil); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec for nil stats")
	}
	attach := &fakeAttachIO{stdout: &nopWriteCloser{}, stderr: &nopWriteCloser{}}
	if err := prov.AttachToContainer(ctx, "default", "proj", "c1", attach); err != nil {
		t.Fatalf("AttachToContainer: %v", err)
	}

	// Verify /metrics/resource endpoint exposes Prometheus metrics consumed by metrics-server
	mRec := httptest.NewRecorder()
	prov.NewMux().ServeHTTP(mRec, httptest.NewRequest(http.MethodGet, "/metrics/resource", nil))
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), "node_cpu_usage_seconds_total") {
		t.Fatalf("unexpected /metrics/resource response code=%d body=%s", mRec.Code, mRec.Body.String())
	}
}
