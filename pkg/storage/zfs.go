package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/oci"
)

const DefaultSparsePoolBytes int64 = 16 * 1024 * 1024 * 1024 // 16 GiB

type Snapshotter interface {
	contracts.VolumeManager
	EnsurePool(ctx context.Context) error
	MaterializeRootfs(ctx context.Context, containerID string, img *oci.PulledImage, ephemeralLimitBytes int64) (string, error)
	DestroyRootfs(ctx context.Context, containerID string) error
	ContainerUsage(ctx context.Context, containerID string) (usedBytes, capBytes uint64, err error)
}

type ZFSSnapshotter struct {
	mu              sync.Mutex
	runner          execseam.Runner
	rootDataset     string // e.g. tank/k3freebsd or k3pool/k3freebsd
	mountBase       string // e.g. /var/db/k3freebsd/zfs
	sparseImagePath string // optional sparse image path for UFS-host zpool auto-bootstrap
	sparseSizeBytes int64
}

func NewZFSSnapshotter(runner execseam.Runner, rootDataset, mountBase string) *ZFSSnapshotter {
	return &ZFSSnapshotter{
		runner:          runner,
		rootDataset:     strings.Trim(rootDataset, "/"),
		mountBase:       mountBase,
		sparseSizeBytes: DefaultSparsePoolBytes,
	}
}

// WithSparsePool enables automatic sparse file-backed zpool bootstrap when the target pool is absent.
func (z *ZFSSnapshotter) WithSparsePool(imagePath string, sizeBytes int64) *ZFSSnapshotter {
	z.sparseImagePath = imagePath
	if sizeBytes > 0 {
		z.sparseSizeBytes = sizeBytes
	}
	return z
}

func validateStorageID(label, id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return contracts.NewError(contracts.ErrInvalidSpec, "invalid "+label+": "+id, nil)
	}
	return nil
}

func shortDigest(chainID string) string {
	s := strings.TrimPrefix(chainID, "sha256:")
	if len(s) > 24 {
		return s[:24]
	}
	return s
}

func (z *ZFSSnapshotter) datasetExists(ctx context.Context, ds string) bool {
	_, err := z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"list", "-H", "-o", "name", ds}})
	return err == nil
}

func (z *ZFSSnapshotter) poolName() string {
	if idx := strings.IndexByte(z.rootDataset, '/'); idx > 0 {
		return z.rootDataset[:idx]
	}
	return z.rootDataset
}

// EnsurePool verifies the ZFS pool and root dataset exist, auto-bootstrapping a sparse file-backed
// zpool when WithSparsePool was configured (ADR-04).
func (z *ZFSSnapshotter) EnsurePool(ctx context.Context) error {
	pool := z.poolName()
	if pool == "" {
		return contracts.NewError(contracts.ErrInvalidSpec, "ZFS root dataset is required", nil)
	}
	if _, err := z.runner.Run(ctx, execseam.Spec{Name: "zpool", Args: []string{"list", "-H", "-o", "name", pool}}); err != nil {
		if z.sparseImagePath == "" {
			return contracts.NewError(contracts.ErrStorageSetup, "zpool "+pool+" unavailable", err)
		}
		if err := os.MkdirAll(filepath.Dir(z.sparseImagePath), 0o750); err != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "mkdir sparse zpool dir failed", err)
		}
		f, ferr := os.OpenFile(z.sparseImagePath, os.O_CREATE|os.O_RDWR, 0o600)
		if ferr != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "create sparse zpool file failed", ferr)
		}
		if st, serr := f.Stat(); serr == nil && st.Size() < z.sparseSizeBytes {
			if terr := f.Truncate(z.sparseSizeBytes); terr != nil {
				_ = f.Close()
				return contracts.NewError(contracts.ErrStorageSetup, "truncate sparse zpool file failed", terr)
			}
		}
		_ = f.Close()
		if _, cerr := z.runner.Run(ctx, execseam.Spec{Name: "zpool", Args: []string{"create", pool, z.sparseImagePath}}); cerr != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "zpool create "+pool+" failed", cerr)
		}
	}
	if !z.datasetExists(ctx, z.rootDataset) {
		if err := os.MkdirAll(z.mountBase, 0o755); err != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "mkdir zfs mountBase failed", err)
		}
		if _, err := z.runner.Run(ctx, execseam.Spec{
			Name: "zfs",
			Args: []string{"create", "-p", "-o", "mountpoint=" + z.mountBase, z.rootDataset},
		}); err != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "zfs create root dataset failed", err)
		}
	}
	return nil
}

func (z *ZFSSnapshotter) MaterializeRootfs(ctx context.Context, containerID string, img *oci.PulledImage, ephemeralLimitBytes int64) (string, error) {
	if err := validateStorageID("containerID", containerID); err != nil {
		return "", err
	}
	if img == nil || len(img.Layers) == 0 {
		return "", contracts.NewError(contracts.ErrInvalidSpec, "image has zero layers", nil)
	}

	z.mu.Lock()
	var prevSnap string
	for i, layer := range img.Layers {
		key := shortDigest(layer.ChainID)
		if err := validateStorageID("layerChainID", key); err != nil {
			z.mu.Unlock()
			return "", err
		}
		layerDS := z.rootDataset + "/layers/" + key
		snapDS := layerDS + "@ro"
		layerMnt := filepath.Join(z.mountBase, "layers", key)

		if !z.datasetExists(ctx, snapDS) {
			if i == 0 {
				if _, err := z.runner.Run(ctx, execseam.Spec{
					Name: "zfs",
					Args: []string{"create", "-p", "-o", "mountpoint=" + layerMnt, layerDS},
				}); err != nil {
					z.mu.Unlock()
					return "", contracts.NewError(contracts.ErrStorageSetup, "zfs create base layer failed", err)
				}
			} else {
				if _, err := z.runner.Run(ctx, execseam.Spec{
					Name: "zfs",
					Args: []string{"clone", "-p", "-o", "mountpoint=" + layerMnt, prevSnap, layerDS},
				}); err != nil {
					z.mu.Unlock()
					return "", contracts.NewError(contracts.ErrStorageSetup, "zfs clone stacked layer failed", err)
				}
			}
			rc, err := layer.Open()
			if err != nil {
				_, _ = z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"destroy", "-rf", layerDS}})
				z.mu.Unlock()
				return "", contracts.NewError(contracts.ErrImagePull, "open layer stream failed", err)
			}
			applyErr := oci.ApplyLayerTar(layerMnt, rc)
			_ = rc.Close()
			if applyErr != nil {
				_, _ = z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"destroy", "-rf", layerDS}})
				z.mu.Unlock()
				return "", applyErr
			}
			if _, err := z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"snapshot", snapDS}}); err != nil {
				_, _ = z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"destroy", "-rf", layerDS}})
				z.mu.Unlock()
				return "", contracts.NewError(contracts.ErrStorageSetup, "zfs snapshot layer failed", err)
			}
		}
		prevSnap = snapDS
	}
	z.mu.Unlock()

	ctrDS := z.rootDataset + "/containers/" + containerID
	rootfsPath := filepath.Join(z.mountBase, "containers", containerID, "root")
	if err := os.MkdirAll(filepath.Dir(rootfsPath), 0o755); err != nil {
		return "", contracts.NewError(contracts.ErrStorageSetup, "mkdir container parent failed", err)
	}
	if _, err := z.runner.Run(ctx, execseam.Spec{
		Name: "zfs",
		Args: []string{"clone", "-p", "-o", "mountpoint=" + rootfsPath, prevSnap, ctrDS},
	}); err != nil {
		return "", contracts.NewError(contracts.ErrStorageSetup, "zfs clone container rootfs failed", err)
	}
	if ephemeralLimitBytes > 0 {
		if _, err := z.runner.Run(ctx, execseam.Spec{
			Name: "zfs",
			Args: []string{"set", fmt.Sprintf("refquota=%d", ephemeralLimitBytes), ctrDS},
		}); err != nil {
			_, _ = z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"destroy", "-rf", ctrDS}})
			return "", contracts.NewError(contracts.ErrStorageSetup, "zfs set refquota failed", err)
		}
	}
	return rootfsPath, nil
}

func (z *ZFSSnapshotter) DestroyRootfs(ctx context.Context, containerID string) error {
	if err := validateStorageID("containerID", containerID); err != nil {
		return err
	}
	ctrDS := z.rootDataset + "/containers/" + containerID
	ctrDir := filepath.Join(z.mountBase, "containers", containerID)
	if z.datasetExists(ctx, ctrDS) {
		_, _ = z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"unmount", "-f", ctrDS}})
		if _, err := z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"destroy", "-rf", ctrDS}}); err != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "zfs destroy container clone failed", err)
		}
	}
	_ = os.RemoveAll(ctrDir)
	return nil
}

func (z *ZFSSnapshotter) ContainerUsage(ctx context.Context, containerID string) (uint64, uint64, error) {
	if err := validateStorageID("containerID", containerID); err != nil {
		return 0, 0, err
	}
	ctrDS := z.rootDataset + "/containers/" + containerID
	res, err := z.runner.Run(ctx, execseam.Spec{
		Name: "zfs",
		Args: []string{"get", "-Hp", "-o", "value", "referenced,refquota", ctrDS},
	})
	if err != nil {
		return 0, 0, contracts.NewError(contracts.ErrStorageSetup, "zfs get usage failed", err)
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	var used, quota uint64
	if len(lines) >= 1 {
		used, _ = strconv.ParseUint(strings.TrimSpace(lines[0]), 10, 64)
	}
	if len(lines) >= 2 {
		quota, _ = strconv.ParseUint(strings.TrimSpace(lines[1]), 10, 64)
	}
	return used, quota, nil
}

func (z *ZFSSnapshotter) ProvisionPVC(ctx context.Context, pvcUID string, capacityBytes int64) (string, error) {
	if err := validateStorageID("pvcUID", pvcUID); err != nil {
		return "", err
	}
	pvcDS := z.rootDataset + "/pvcs/" + pvcUID
	mnt := filepath.Join(z.mountBase, "pvcs", pvcUID)
	if z.datasetExists(ctx, pvcDS) {
		return mnt, nil
	}
	args := []string{"create", "-p", "-o", "mountpoint=" + mnt}
	if capacityBytes > 0 {
		args = append(args, "-o", fmt.Sprintf("refquota=%d", capacityBytes))
	}
	args = append(args, pvcDS)
	if _, err := z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: args}); err != nil {
		return "", contracts.NewError(contracts.ErrStorageSetup, "zfs create PVC failed", err)
	}
	return mnt, nil
}

func (z *ZFSSnapshotter) DeletePVC(ctx context.Context, pvcUID string) error {
	if err := validateStorageID("pvcUID", pvcUID); err != nil {
		return err
	}
	pvcDS := z.rootDataset + "/pvcs/" + pvcUID
	if !z.datasetExists(ctx, pvcDS) {
		return nil
	}
	_, _ = z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"unmount", "-f", pvcDS}})
	if _, err := z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"destroy", "-rf", pvcDS}}); err != nil {
		return contracts.NewError(contracts.ErrStorageSetup, "zfs destroy PVC failed", err)
	}
	return nil
}
