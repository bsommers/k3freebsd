package provisioner_test

import (
	"context"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/provisioner"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

type fakeVolMgr struct {
	created map[string]int64
}

func (f *fakeVolMgr) ProvisionPVC(_ context.Context, uid string, capBytes int64) (string, error) {
	f.created[uid] = capBytes
	return "/var/db/k3freebsd/zfs/pvcs/" + uid, nil
}

func (f *fakeVolMgr) DeletePVC(_ context.Context, uid string) error {
	delete(f.created, uid)
	return nil
}

func TestProvisionClaimCreatesDatasetAndNodePinnedPV(t *testing.T) {
	vm := &fakeVolMgr{created: make(map[string]int64)}
	sc := "zfs-local"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("pvc-123"),
			Namespace: "default",
			Name:      "db-data",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &sc,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("2Gi"),
				},
			},
		},
	}

	pv, err := provisioner.ProvisionClaim(context.Background(), vm, pvc, "freebsd-dev")
	if err != nil {
		t.Fatal(err)
	}
	if vm.created["pvc-123"] != 2*1024*1024*1024 {
		t.Fatalf("unexpected refquota bytes: %d", vm.created["pvc-123"])
	}
	if pv.Spec.Local == nil || pv.Spec.Local.Path != "/var/db/k3freebsd/zfs/pvcs/pvc-123" {
		t.Fatalf("unexpected PV local path: %+v", pv.Spec)
	}
	terms := pv.Spec.NodeAffinity.Required.NodeSelectorTerms
	if len(terms) != 1 || terms[0].MatchExpressions[0].Values[0] != "freebsd-dev" {
		t.Fatalf("unexpected node affinity: %+v", pv.Spec.NodeAffinity)
	}

	// Verify validation error on missing UID
	if _, err := provisioner.ProvisionClaim(context.Background(), vm, &corev1.PersistentVolumeClaim{}, "freebsd-dev"); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec, got %v", err)
	}
}

func TestControllerProvisionBindAndReclaimLifecycle(t *testing.T) {
	ctx := context.Background()
	vm := &fakeVolMgr{created: make(map[string]int64)}
	client := fake.NewClientset()
	ctrl := provisioner.NewController(client, vm, "freebsd-dev")

	if err := ctrl.EnsureStorageClass(ctx); err != nil {
		t.Fatalf("EnsureStorageClass: %v", err)
	}
	// Second call must be idempotent
	if err := ctrl.EnsureStorageClass(ctx); err != nil {
		t.Fatalf("EnsureStorageClass idempotent: %v", err)
	}

	sc := provisioner.DefaultStorageClassName
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("pvc-xyz"),
			Namespace: "default",
			Name:      "pgdata",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &sc,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("5Gi"),
				},
			},
		},
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce provision: %v", err)
	}

	boundPVC, err := client.CoreV1().PersistentVolumeClaims("default").Get(ctx, "pgdata", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if boundPVC.Spec.VolumeName != "pvc-pvc-xyz" || boundPVC.Status.Phase != corev1.ClaimBound {
		t.Fatalf("expected Bound PVC, got %+v", boundPVC)
	}

	// Simulate PVC deletion transitioning PV to Released
	pv, err := client.CoreV1().PersistentVolumes().Get(ctx, "pvc-pvc-xyz", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pv.Status.Phase = corev1.VolumeReleased
	if _, err := client.CoreV1().PersistentVolumes().UpdateStatus(ctx, pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := client.CoreV1().PersistentVolumeClaims("default").Delete(ctx, "pgdata", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	if err := ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce reclaim: %v", err)
	}
	if _, exists := vm.created["pvc-xyz"]; exists {
		t.Fatalf("expected ZFS dataset pvc-xyz deleted on PV release")
	}

	// Verify Run exits cleanly on context cancellation
	runCtx, cancel := context.WithCancel(ctx)
	cancel()
	if err := ctrl.Run(runCtx, 0); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestControllerWaitForFirstConsumerRespectsSelectedNode(t *testing.T) {
	ctx := context.Background()
	vm := &fakeVolMgr{created: make(map[string]int64)}
	wffc := storagev1.VolumeBindingWaitForFirstConsumer
	scName := "zfs-local"
	client := fake.NewClientset(&storagev1.StorageClass{
		ObjectMeta:        metav1.ObjectMeta{Name: scName},
		Provisioner:       provisioner.ProvisionerName,
		VolumeBindingMode: &wffc,
	})
	ctrl := provisioner.NewController(client, vm, "freebsd-dev").WithSkipEnsureStorageClass()

	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			UID:       types.UID("pvc-wffc"),
			Namespace: "default",
			Name:      "data",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &scName,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
			},
		},
	}
	if _, err := client.CoreV1().PersistentVolumeClaims("default").Create(ctx, pvc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	// Without selected-node annotation, WaitForFirstConsumer must stay unbound
	if err := ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(vm.created) != 0 {
		t.Fatalf("expected no provisioning before selected-node is set")
	}

	// Setting selected-node triggers provisioning & binding
	pvc.Annotations = map[string]string{"volume.kubernetes.io/selected-node": "freebsd-dev"}
	if _, err := client.CoreV1().PersistentVolumeClaims("default").Update(ctx, pvc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.ReconcileOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := vm.created["pvc-wffc"]; !ok {
		t.Fatalf("expected WaitForFirstConsumer PVC provisioned once selected-node matched")
	}
}
