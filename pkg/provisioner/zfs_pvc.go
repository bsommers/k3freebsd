package provisioner

import (
	"context"
	"strings"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	ProvisionerName         = "k3freebsd.io/zfs-local"
	DefaultStorageClassName = "zfs-local"
	annProvisionedBy        = "pv.kubernetes.io/provisioned-by"
	annPVCUID               = "k3freebsd.io/pvc-uid"
)

// ProvisionClaim provisions a local ZFS dataset via contracts.VolumeManager and synthesizes
// a node-pinned local PersistentVolume.
func ProvisionClaim(ctx context.Context, vm contracts.VolumeManager, pvc *corev1.PersistentVolumeClaim, nodeName string) (*corev1.PersistentVolume, error) {
	if vm == nil {
		return nil, contracts.NewError(contracts.ErrPrerequisite, "volume manager is nil", nil)
	}
	if pvc == nil || string(pvc.UID) == "" {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "valid PVC UID required", nil)
	}
	if nodeName == "" {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "nodeName is required", nil)
	}
	qty := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	capBytes := qty.Value()
	if capBytes <= 0 {
		capBytes = 1024 * 1024 * 1024 // 1Gi default
	}
	hostPath, err := vm.ProvisionPVC(ctx, string(pvc.UID), capBytes)
	if err != nil {
		return nil, err
	}
	return BuildLocalPV(pvc, nodeName, hostPath), nil
}

// BuildLocalPV builds a node-pinned local PersistentVolume bound to pvc.
func BuildLocalPV(pvc *corev1.PersistentVolumeClaim, nodeName, hostPath string) *corev1.PersistentVolume {
	sc := ""
	if pvc.Spec.StorageClassName != nil {
		sc = *pvc.Spec.StorageClassName
	}
	modes := pvc.Spec.AccessModes
	if len(modes) == 0 {
		modes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
	}
	fsMode := corev1.PersistentVolumeFilesystem
	if pvc.Spec.VolumeMode != nil {
		fsMode = *pvc.Spec.VolumeMode
	}
	return &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{
			Name: "pvc-" + string(pvc.UID),
			Annotations: map[string]string{
				annProvisionedBy: ProvisionerName,
				annPVCUID:        string(pvc.UID),
			},
		},
		Spec: corev1.PersistentVolumeSpec{
			Capacity:                      pvc.Spec.Resources.Requests,
			AccessModes:                   modes,
			PersistentVolumeReclaimPolicy: corev1.PersistentVolumeReclaimDelete,
			StorageClassName:              sc,
			VolumeMode:                    &fsMode,
			PersistentVolumeSource: corev1.PersistentVolumeSource{
				Local: &corev1.LocalVolumeSource{Path: hostPath},
			},
			ClaimRef: &corev1.ObjectReference{
				Namespace: pvc.Namespace,
				Name:      pvc.Name,
				UID:       pvc.UID,
			},
			NodeAffinity: &corev1.VolumeNodeAffinity{
				Required: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{
							Key:      "kubernetes.io/hostname",
							Operator: corev1.NodeSelectorOpIn,
							Values:   []string{nodeName},
						}},
					}},
				},
			},
		},
	}
}

// ReleasePV deletes the backing ZFS dataset for a Released PersistentVolume provisioned by k3freebsd.
func ReleasePV(ctx context.Context, vm contracts.VolumeManager, pv *corev1.PersistentVolume) error {
	if vm == nil {
		return contracts.NewError(contracts.ErrPrerequisite, "volume manager is nil", nil)
	}
	if pv == nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "persistent volume is nil", nil)
	}
	pvcUID := pv.Annotations[annPVCUID]
	if pvcUID == "" && pv.Spec.ClaimRef != nil {
		pvcUID = string(pv.Spec.ClaimRef.UID)
	}
	if pvcUID == "" && strings.HasPrefix(pv.Name, "pvc-") {
		pvcUID = strings.TrimPrefix(pv.Name, "pvc-")
	}
	if pvcUID == "" {
		return contracts.NewError(contracts.ErrInvalidSpec, "unable to determine PVC UID from PV "+pv.Name, nil)
	}
	return vm.DeletePVC(ctx, pvcUID)
}

// Controller reconciles Pending PVCs targeting k3freebsd.io/zfs-local and reclaims Released PVs.
type Controller struct {
	client           kubernetes.Interface
	vm               contracts.VolumeManager
	nodeName         string
	storageClassName string
	skipEnsureSC     bool
}

// NewController constructs a dynamic ZFS local PVC provisioner controller.
func NewController(client kubernetes.Interface, vm contracts.VolumeManager, nodeName string) *Controller {
	return &Controller{
		client:           client,
		vm:               vm,
		nodeName:         nodeName,
		storageClassName: DefaultStorageClassName,
	}
}

// WithSkipEnsureStorageClass disables creating the StorageClass in Run when bootstrap addons manage it.
func (c *Controller) WithSkipEnsureStorageClass() *Controller {
	c.skipEnsureSC = true
	return c
}

// EnsureStorageClass idempotently creates the default zfs-local StorageClass.
func (c *Controller) EnsureStorageClass(ctx context.Context) error {
	if c.client == nil {
		return contracts.NewError(contracts.ErrPrerequisite, "kubernetes client is nil", nil)
	}
	_, err := c.client.StorageV1().StorageClasses().Get(ctx, c.storageClassName, metav1.GetOptions{})
	if err == nil {
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return contracts.NewError(contracts.ErrInternal, "failed to get storageclass", err)
	}

	reclaim := corev1.PersistentVolumeReclaimDelete
	binding := storagev1.VolumeBindingImmediate
	sc := &storagev1.StorageClass{
		ObjectMeta: metav1.ObjectMeta{
			Name: c.storageClassName,
			Annotations: map[string]string{
				"storageclass.kubernetes.io/is-default-class": "true",
			},
		},
		Provisioner:       ProvisionerName,
		ReclaimPolicy:     &reclaim,
		VolumeBindingMode: &binding,
	}
	_, err = c.client.StorageV1().StorageClasses().Create(ctx, sc, metav1.CreateOptions{})
	if err != nil && !apierrors.IsAlreadyExists(err) {
		return contracts.NewError(contracts.ErrInternal, "failed to create storageclass", err)
	}
	return nil
}

// ReconcileOnce provisions all Pending k3freebsd.io/zfs-local PVCs and cleans up Released PVs.
func (c *Controller) ReconcileOnce(ctx context.Context) error {
	if c.client == nil || c.vm == nil {
		return contracts.NewError(contracts.ErrPrerequisite, "controller requires kubernetes client and volume manager", nil)
	}

	managedClasses := map[string]bool{c.storageClassName: true}
	waitForConsumer := map[string]bool{}
	if scList, err := c.client.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{}); err == nil {
		for _, sc := range scList.Items {
			if sc.Provisioner == ProvisionerName {
				managedClasses[sc.Name] = true
				if sc.VolumeBindingMode != nil && *sc.VolumeBindingMode == storagev1.VolumeBindingWaitForFirstConsumer {
					waitForConsumer[sc.Name] = true
				}
			}
		}
	}

	pvcList, err := c.client.CoreV1().PersistentVolumeClaims(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return contracts.NewError(contracts.ErrInternal, "list PVCs failed", err)
	}
	for i := range pvcList.Items {
		pvc := &pvcList.Items[i]
		if pvc.Spec.VolumeName != "" || pvc.Status.Phase == corev1.ClaimBound || pvc.DeletionTimestamp != nil {
			continue
		}
		scName := ""
		if pvc.Spec.StorageClassName != nil {
			scName = *pvc.Spec.StorageClassName
		}
		if !managedClasses[scName] && pvc.Annotations["volume.beta.kubernetes.io/storage-provisioner"] != ProvisionerName &&
			pvc.Annotations["volume.kubernetes.io/storage-provisioner"] != ProvisionerName {
			continue
		}
		if waitForConsumer[scName] {
			selectedNode := pvc.Annotations["volume.kubernetes.io/selected-node"]
			if selectedNode != c.nodeName {
				continue
			}
		}
		if err := c.provisionAndBind(ctx, pvc); err != nil {
			return err
		}
	}

	pvList, err := c.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return contracts.NewError(contracts.ErrInternal, "list PVs failed", err)
	}
	for i := range pvList.Items {
		pv := &pvList.Items[i]
		if pv.Annotations[annProvisionedBy] != ProvisionerName {
			continue
		}
		if pv.Status.Phase != corev1.VolumeReleased || pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
			continue
		}
		if err := ReleasePV(ctx, c.vm, pv); err != nil {
			return err
		}
		if err := c.client.CoreV1().PersistentVolumes().Delete(ctx, pv.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return contracts.NewError(contracts.ErrInternal, "delete released PV failed", err)
		}
	}
	return nil
}

func (c *Controller) provisionAndBind(ctx context.Context, pvc *corev1.PersistentVolumeClaim) error {
	pvName := "pvc-" + string(pvc.UID)
	pv, err := c.client.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		built, pErr := ProvisionClaim(ctx, c.vm, pvc, c.nodeName)
		if pErr != nil {
			return pErr
		}
		built.Status.Phase = corev1.VolumeBound
		pv, err = c.client.CoreV1().PersistentVolumes().Create(ctx, built, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return contracts.NewError(contracts.ErrInternal, "create PV failed", err)
		}
		if apierrors.IsAlreadyExists(err) {
			pv, err = c.client.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
		}
	}
	if err != nil {
		return contracts.NewError(contracts.ErrInternal, "get PV failed", err)
	}

	cp := pvc.DeepCopy()
	cp.Spec.VolumeName = pv.Name
	if _, err := c.client.CoreV1().PersistentVolumeClaims(cp.Namespace).Update(ctx, cp, metav1.UpdateOptions{}); err != nil {
		return contracts.NewError(contracts.ErrInternal, "bind PVC spec failed", err)
	}
	cp.Status.Phase = corev1.ClaimBound
	cp.Status.Capacity = pv.Spec.Capacity
	cp.Status.AccessModes = pv.Spec.AccessModes
	_, _ = c.client.CoreV1().PersistentVolumeClaims(cp.Namespace).UpdateStatus(ctx, cp, metav1.UpdateOptions{})
	return nil
}

// Run periodically reconciles PVCs and Released PVs until ctx is cancelled.
func (c *Controller) Run(ctx context.Context, interval time.Duration) error {
	if interval <= 0 {
		interval = 2 * time.Second
	}
	if !c.skipEnsureSC {
		if err := c.EnsureStorageClass(ctx); err != nil {
			return err
		}
	}
	if err := c.ReconcileOnce(ctx); err != nil {
		return err
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			_ = c.ReconcileOnce(ctx)
		}
	}
}
