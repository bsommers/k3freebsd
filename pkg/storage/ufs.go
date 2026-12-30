package storage

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/oci"
)

// UFSSnapshotter provides a pure-directory fallback implementing Snapshotter on UFS-only hosts
// (--storage-driver=ufs or automatic fallback when ZFS is unavailable).
type UFSSnapshotter struct {
	mu      sync.Mutex
	runner  execseam.Runner
	baseDir string
	quotas  map[string]uint64
}

func NewUFSSnapshotter(runner execseam.Runner, baseDir string) *UFSSnapshotter {
	return &UFSSnapshotter{
		runner:  runner,
		baseDir: baseDir,
		quotas:  make(map[string]uint64),
	}
}

func (u *UFSSnapshotter) EnsurePool(_ context.Context) error {
	for _, sub := range []string{"layers", "containers", "pvcs"} {
		if err := os.MkdirAll(filepath.Join(u.baseDir, sub), 0o755); err != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "mkdir ufs storage dir failed", err)
		}
	}
	return nil
}

func (u *UFSSnapshotter) MaterializeRootfs(ctx context.Context, containerID string, img *oci.PulledImage, ephemeralLimitBytes int64) (string, error) {
	if err := validateStorageID("containerID", containerID); err != nil {
		return "", err
	}
	if img == nil || len(img.Layers) == 0 {
		return "", contracts.NewError(contracts.ErrInvalidSpec, "image has zero layers", nil)
	}
	if err := u.EnsurePool(ctx); err != nil {
		return "", err
	}

	u.mu.Lock()
	var prevDir string
	for i, layer := range img.Layers {
		key := shortDigest(layer.ChainID)
		if err := validateStorageID("layerChainID", key); err != nil {
			u.mu.Unlock()
			return "", err
		}
		layerDir := filepath.Join(u.baseDir, "layers", key, "fs")
		doneMarker := filepath.Join(u.baseDir, "layers", key, ".complete")

		if _, err := os.Stat(doneMarker); err != nil {
			_ = os.RemoveAll(filepath.Join(u.baseDir, "layers", key))
			if err := os.MkdirAll(layerDir, 0o755); err != nil {
				u.mu.Unlock()
				return "", contracts.NewError(contracts.ErrStorageSetup, "mkdir ufs layer failed", err)
			}
			if i > 0 {
				if err := copyTree(prevDir, layerDir); err != nil {
					_ = os.RemoveAll(filepath.Join(u.baseDir, "layers", key))
					u.mu.Unlock()
					return "", contracts.NewError(contracts.ErrStorageSetup, "copy parent ufs layer failed", err)
				}
			}
			rc, err := layer.Open()
			if err != nil {
				_ = os.RemoveAll(filepath.Join(u.baseDir, "layers", key))
				u.mu.Unlock()
				return "", contracts.NewError(contracts.ErrImagePull, "open layer stream failed", err)
			}
			applyErr := oci.ApplyLayerTar(layerDir, rc)
			_ = rc.Close()
			if applyErr != nil {
				_ = os.RemoveAll(filepath.Join(u.baseDir, "layers", key))
				u.mu.Unlock()
				return "", applyErr
			}
			if err := os.WriteFile(doneMarker, []byte("ok\n"), 0o644); err != nil {
				_ = os.RemoveAll(filepath.Join(u.baseDir, "layers", key))
				u.mu.Unlock()
				return "", contracts.NewError(contracts.ErrStorageSetup, "write layer marker failed", err)
			}
		}
		prevDir = layerDir
	}
	u.mu.Unlock()

	ctrBase := filepath.Join(u.baseDir, "containers", containerID)
	rootfsPath := filepath.Join(ctrBase, "root")
	_ = os.RemoveAll(ctrBase)
	if err := os.MkdirAll(rootfsPath, 0o755); err != nil {
		return "", contracts.NewError(contracts.ErrStorageSetup, "mkdir ufs container rootfs failed", err)
	}
	if err := copyTree(prevDir, rootfsPath); err != nil {
		_ = os.RemoveAll(ctrBase)
		return "", contracts.NewError(contracts.ErrStorageSetup, "copy ufs container rootfs failed", err)
	}
	if ephemeralLimitBytes > 0 {
		u.mu.Lock()
		u.quotas[containerID] = uint64(ephemeralLimitBytes)
		u.mu.Unlock()
	}
	return rootfsPath, nil
}

func (u *UFSSnapshotter) DestroyRootfs(_ context.Context, containerID string) error {
	if err := validateStorageID("containerID", containerID); err != nil {
		return err
	}
	u.mu.Lock()
	delete(u.quotas, containerID)
	u.mu.Unlock()
	ctrBase := filepath.Join(u.baseDir, "containers", containerID)
	if err := os.RemoveAll(ctrBase); err != nil {
		return contracts.NewError(contracts.ErrStorageSetup, "remove ufs container rootfs failed", err)
	}
	return nil
}

func (u *UFSSnapshotter) ContainerUsage(_ context.Context, containerID string) (uint64, uint64, error) {
	if err := validateStorageID("containerID", containerID); err != nil {
		return 0, 0, err
	}
	rootfsPath := filepath.Join(u.baseDir, "containers", containerID, "root")
	if _, err := os.Stat(rootfsPath); err != nil {
		return 0, 0, contracts.NewError(contracts.ErrNotFound, "container rootfs not found", err)
	}
	var used uint64
	_ = filepath.WalkDir(rootfsPath, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil && info.Mode().IsRegular() {
			used += uint64(info.Size())
		}
		return nil
	})
	u.mu.Lock()
	quota := u.quotas[containerID]
	u.mu.Unlock()
	return used, quota, nil
}

func (u *UFSSnapshotter) ProvisionPVC(ctx context.Context, pvcUID string, _ int64) (string, error) {
	if err := validateStorageID("pvcUID", pvcUID); err != nil {
		return "", err
	}
	if err := u.EnsurePool(ctx); err != nil {
		return "", err
	}
	mnt := filepath.Join(u.baseDir, "pvcs", pvcUID)
	if err := os.MkdirAll(mnt, 0o755); err != nil {
		return "", contracts.NewError(contracts.ErrStorageSetup, "mkdir ufs PVC failed", err)
	}
	return mnt, nil
}

func (u *UFSSnapshotter) DeletePVC(_ context.Context, pvcUID string) error {
	if err := validateStorageID("pvcUID", pvcUID); err != nil {
		return err
	}
	mnt := filepath.Join(u.baseDir, "pvcs", pvcUID)
	if err := os.RemoveAll(mnt); err != nil {
		return contracts.NewError(contracts.ErrStorageSetup, "remove ufs PVC failed", err)
	}
	return nil
}

// SelectSnapshotter selects ZFS, UFS, or automatic ZFS-with-UFS-fallback storage.
func SelectSnapshotter(ctx context.Context, runner execseam.Runner, driver, rootDataset, dataDir string, sparsePoolSizeBytes int64) (Snapshotter, error) {
	switch driver {
	case "zfs":
		z := NewZFSSnapshotter(runner, rootDataset, filepath.Join(dataDir, "zfs"))
		if sparsePoolSizeBytes > 0 {
			z.WithSparsePool(filepath.Join(dataDir, "zpool.img"), sparsePoolSizeBytes)
		}
		if err := z.EnsurePool(ctx); err != nil {
			return nil, err
		}
		return z, nil
	case "ufs":
		u := NewUFSSnapshotter(runner, filepath.Join(dataDir, "ufs"))
		if err := u.EnsurePool(ctx); err != nil {
			return nil, err
		}
		return u, nil
	case "", "auto":
		if rootDataset != "" {
			z := NewZFSSnapshotter(runner, rootDataset, filepath.Join(dataDir, "zfs"))
			if sparsePoolSizeBytes > 0 {
				z.WithSparsePool(filepath.Join(dataDir, "zpool.img"), sparsePoolSizeBytes)
			}
			if err := z.EnsurePool(ctx); err == nil {
				return z, nil
			}
		}
		u := NewUFSSnapshotter(runner, filepath.Join(dataDir, "ufs"))
		if err := u.EnsurePool(ctx); err != nil {
			return nil, err
		}
		return u, nil
	default:
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "unknown storage driver: "+driver, nil)
	}
}

func copyTree(srcRoot, dstRoot string) error {
	return filepath.WalkDir(srcRoot, func(srcPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(srcRoot, srcPath)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dstPath := filepath.Join(dstRoot, rel)
		info, err := os.Lstat(srcPath)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err := os.Readlink(srcPath)
			if err != nil {
				return err
			}
			_ = os.RemoveAll(dstPath)
			return os.Symlink(link, dstPath)
		case info.IsDir():
			return os.MkdirAll(dstPath, info.Mode()&0o7777|0o700)
		case info.Mode().IsRegular():
			_ = os.RemoveAll(dstPath)
			in, err := os.Open(srcPath)
			if err != nil {
				return err
			}
			out, err := os.OpenFile(dstPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode()&0o7777)
			if err != nil {
				_ = in.Close()
				return err
			}
			_, cpErr := io.Copy(out, in)
			_ = in.Close()
			closeErr := out.Close()
			if cpErr != nil {
				return cpErr
			}
			return closeErr
		default:
			return nil
		}
	})
}
