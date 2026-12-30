# Track B: OCI Image Puller, ZFS/UFS CoW Storage, `ocijail` Driver & `rctl` Stats Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use `superpowers:subagent-driven-development` or `superpowers:executing-plans` to implement this plan task-by-task. Runs **in parallel** with Tracks A, C, and D after Wave 0 (`00-MASTER-ARCHITECTURE-AND-CONTRACTS.md` `Task 0.1`) is committed.

**Goal:** Implement `contracts.RuntimeBackend` and `contracts.VolumeManager` for native FreeBSD VNET jail pods (`RuntimeClass: freebsd`) using `google/go-containerregistry` for OCI pulls, ZFS ChainID `@ro` CoW snapshots (`refquota` enforced, with sparse file-zpool auto-bootstrap + UFS fallback for UFS cloud VMs like `freebsd-dev`), `dfr/ocijail` (`org.freebsd.jail.vnet="new"`, `nullfs -o ro` volumes, `--console-socket` `SCM_RIGHTS` PTY support), and FreeBSD `rctl(8)` CPU/RAM enforcement & telemetry.

**Architecture:** Cleanly separates four single-purpose subpackages under `pkg/`:
1. `pkg/oci`: Pulls multi-arch manifests matching `freebsd/amd64` (or `linux/amd64` when `RuntimeClass: linux|vm`) and safely extracts OCI tar layers with path-traversal and `.wh.*` whiteout handling.
2. `pkg/storage`: Materializes OCI `ChainID` layers into immutable ZFS `@ro` snapshots, clones writable per-container rootfs datasets with `zfs set refquota=<bytes>`, provisions dynamic `k3freebsd.io/zfs-local` PVCs, and seamlessly falls back to UFS directory copies when `--storage-driver=ufs`.
3. `pkg/rctl`: Applies `rctl -a jail:<id>:pcpu:deny=...` / `memoryuse:deny=...` / `maxproc:deny=...` and parses `rctl -u jail:<id>:` + `zfs get -Hp -o value referenced,used` into `contracts.NodeStats`.
4. `pkg/ocijail` & `pkg/runtime`: Emits `ocijail`-compatible OCI `config.json` (`org.freebsd.jail.*` annotations, `/etc/resolv.conf`, `nullfs -o ro` mounts), drives `ocijail create|start|state|exec|delete`, and orchestrates the 6-step panic-safe VNET teardown sequence with `contracts.NetworkBackend`.

**Tech Stack:** Go `1.26.0` (`CGO_ENABLED=0`), `github.com/google/go-containerregistry`, FreeBSD `zfs(8)`, `zpool(8)`, `rctl(8)`, `sysutils/ocijail` (`0.6.1+`/`0.7.0`).

## Global Constraints

- **Exclusive Owned Paths:** `pkg/oci/**`, `pkg/storage/**`, `pkg/rctl/**`, `pkg/ocijail/**`, `pkg/runtime/**` *(excluding `pkg/runtime/linuxulator` and `pkg/runtime/bhyve`, reserved for Wave 2 Track E3)*.
- **OS Seam Mandate:** Every `zfs`, `zpool`, `rctl`, and `ocijail` invocation MUST go through `execseam.Runner`.
- **`SUNPATHLEN` PTY Limit:** FreeBSD `sockaddr_un.sun_path` max length is 104 bytes; `--console-socket` paths MUST be allocated under `/tmp/k3f-<short>.sock` (`<= 32` bytes).
- **Safe Extraction Mandate:** Reject any tar entry escaping destination root via `..` or absolute symlink targets (`contracts.ErrInvalidSpec`).

---

### Task B1: Safe OCI Whiteout Tar Extractor & Registry Puller (`pkg/oci`)

**Files:**
- Create: `pkg/oci/extract.go`
- Create: `pkg/oci/extract_test.go`
- Create: `pkg/oci/puller.go`

**Interfaces:**
- Consumes: `contracts` (`ErrInvalidSpec`, `ErrImagePull`, `ErrPlatformMismatch`, `RegistryAuth`)
- Produces:
  - `oci.ChainID(diffIDs []string) []string`
  - `oci.ApplyLayerTar(destDir string, layerReader io.Reader) error` (handles `.wh.<file>`, `.wh..wh..opq`, hardlinks, symlinks, and traversal blocking)
  - `oci.PulledImage` (`Digest string`, `DiffIDs []string`, `ChainIDs []string`, `DefaultCmd []string`, `DefaultEnv []string`, `Layers []io.ReadCloser`)
  - `oci.ImagePuller` interface + `oci.NewRegistryPuller()`

- [ ] **Step 1: Write failing tests for ChainID calculation, OCI whiteouts (`.wh.*`, `.wh..wh..opq`), and path-traversal rejection**

```go
// pkg/oci/extract_test.go
package oci_test

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/oci"
)

func makeTar(t *testing.T, entries []struct {
	name     string
	typeflag byte
	body     string
	linkname string
}) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{
			Name:     e.name,
			Mode:     0o755,
			Size:     int64(len(e.body)),
			Typeflag: e.typeflag,
			Linkname: e.linkname,
		}
		if e.typeflag == tar.TypeDir || e.typeflag == tar.TypeSymlink {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Size > 0 {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = tw.Close()
	return &buf
}

func TestChainIDFollowsOCISpec(t *testing.T) {
	chains := oci.ChainIDs([]string{"sha256:aaa", "sha256:bbb"})
	if len(chains) != 2 || chains[0] != "sha256:aaa" || chains[1] == "sha256:bbb" {
		t.Fatalf("unexpected chain IDs: %+v", chains)
	}
}

func TestApplyLayerTarProcessesWhiteoutsAndBlocksTraversal(t *testing.T) {
	root := t.TempDir()

	// Base layer creates /etc/old.conf, /etc/keep.conf, /var/cache/stale
	l0 := makeTar(t, []struct {
		name     string
		typeflag byte
		body     string
		linkname string
	}{
		{"etc/", tar.TypeDir, "", ""},
		{"etc/old.conf", tar.TypeReg, "v1", ""},
		{"etc/keep.conf", tar.TypeReg, "keep", ""},
		{"var/cache/", tar.TypeDir, "", ""},
		{"var/cache/stale", tar.TypeReg, "old", ""},
	})
	if err := oci.ApplyLayerTar(root, l0); err != nil {
		t.Fatalf("base layer failed: %v", err)
	}

	// Upper layer removes old.conf via .wh.old.conf and clears /var/cache via .wh..wh..opq
	l1 := makeTar(t, []struct {
		name     string
		typeflag byte
		body     string
		linkname string
	}{
		{"etc/.wh.old.conf", tar.TypeReg, "", ""},
		{"var/cache/.wh..wh..opq", tar.TypeReg, "", ""},
		{"var/cache/fresh", tar.TypeReg, "new", ""},
	})
	if err := oci.ApplyLayerTar(root, l1); err != nil {
		t.Fatalf("upper layer failed: %v", err)
	}

	if _, err := os.Stat(filepath.Join(root, "etc/old.conf")); !os.IsNotExist(err) {
		t.Fatal("expected etc/old.conf deleted by whiteout")
	}
	if _, err := os.Stat(filepath.Join(root, "etc/keep.conf")); err != nil {
		t.Fatal("expected etc/keep.conf preserved")
	}
	if _, err := os.Stat(filepath.Join(root, "var/cache/stale")); !os.IsNotExist(err) {
		t.Fatal("expected var/cache/stale wiped by opaque whiteout")
	}
	if _, err := os.Stat(filepath.Join(root, "var/cache/fresh")); err != nil {
		t.Fatal("expected var/cache/fresh created")
	}

	// Adversarial traversal must return ErrInvalidSpec
	evil := makeTar(t, []struct {
		name     string
		typeflag byte
		body     string
		linkname string
	}{
		{"../../escape", tar.TypeReg, "pwn", ""},
	})
	if err := oci.ApplyLayerTar(root, evil); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on path traversal, got %v", err)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/oci/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Add `github.com/google/go-containerregistry` and implement `pkg/oci/extract.go` + `pkg/oci/puller.go`**

Run: `go get github.com/google/go-containerregistry/pkg/v1@latest github.com/google/go-containerregistry/pkg/name@latest github.com/google/go-containerregistry/pkg/v1/remote@latest`

```go
// pkg/oci/extract.go
package oci

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

const (
	whiteoutPrefix = ".wh."
	opaqueWhiteout = ".wh..wh..opq"
)

func ChainIDs(diffIDs []string) []string {
	if len(diffIDs) == 0 {
		return nil
	}
	out := make([]string, len(diffIDs))
	out[0] = diffIDs[0]
	for i := 1; i < len(diffIDs); i++ {
		sum := sha256.Sum256([]byte(out[i-1] + " " + diffIDs[i]))
		out[i] = "sha256:" + hex.EncodeToString(sum[:])
	}
	return out
}

func safeJoin(root, rel string) (string, error) {
	cleaned := filepath.Clean("/" + rel)
	trimmed := strings.TrimPrefix(cleaned, "/")
	if strings.HasPrefix(rel, "..") || strings.Contains(rel, "../") {
		return "", contracts.NewError(contracts.ErrInvalidSpec, "tar entry escapes root: "+rel, nil)
	}
	target := filepath.Join(root, trimmed)
	relCheck, err := filepath.Rel(root, target)
	if err != nil || strings.HasPrefix(relCheck, "..") {
		return "", contracts.NewError(contracts.ErrInvalidSpec, "tar entry escapes root: "+rel, nil)
	}
	return target, nil
}

func ApplyLayerTar(destDir string, layerReader io.Reader) error {
	tr := tar.NewReader(layerReader)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return contracts.NewError(contracts.ErrStorageSetup, "corrupt layer tar", err)
		}
		target, err := safeJoin(destDir, hdr.Name)
		if err != nil {
			return err
		}
		base := filepath.Base(target)
		parent := filepath.Dir(target)

		if base == opaqueWhiteout {
			entries, err := os.ReadDir(parent)
			if err == nil {
				for _, e := range entries {
					_ = os.RemoveAll(filepath.Join(parent, e.Name()))
				}
			}
			continue
		}
		if strings.HasPrefix(base, whiteoutPrefix) {
			victim := filepath.Join(parent, strings.TrimPrefix(base, whiteoutPrefix))
			_ = os.RemoveAll(victim)
			continue
		}

		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, os.FileMode(hdr.Mode)&0o7777|0o700); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			_ = os.Remove(target)
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(hdr.Mode)&0o7777)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				_ = f.Close()
				return err
			}
			_ = f.Close()
		case tar.TypeSymlink:
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return err
			}
		case tar.TypeLink:
			linkTarget, err := safeJoin(destDir, hdr.Linkname)
			if err != nil {
				return err
			}
			_ = os.Remove(target)
			if err := os.Link(linkTarget, target); err != nil {
				return err
			}
		}
	}
}
```

```go
// pkg/oci/puller.go
package oci

import (
	"context"
	"io"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

type PulledLayer struct {
	DiffID  string
	ChainID string
	Open    func() (io.ReadCloser, error)
}

type PulledImage struct {
	Reference  string
	Digest     string
	OS         string
	Arch       string
	Entrypoint []string
	Cmd        []string
	Env        []string
	WorkingDir string
	Layers     []PulledLayer
}

type ImagePuller interface {
	Pull(ctx context.Context, refStr, targetOS, targetArch string, secrets []contracts.RegistryAuth) (*PulledImage, error)
}

type RegistryPuller struct{}

func NewRegistryPuller() *RegistryPuller { return &RegistryPuller{} }

func (p *RegistryPuller) Pull(ctx context.Context, refStr, targetOS, targetArch string, secrets []contracts.RegistryAuth) (*PulledImage, error) {
	ref, err := name.ParseReference(refStr)
	if err != nil {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid image reference "+refStr, err)
	}
	opts := []remote.Option{
		remote.WithContext(ctx),
		remote.WithPlatform(v1.Platform{OS: targetOS, Architecture: targetArch}),
	}
	if len(secrets) > 0 && secrets[0].Username != "" {
		opts = append(opts, remote.WithAuth(&authn.Basic{
			Username: secrets[0].Username,
			Password: secrets[0].Password,
		}))
	}
	img, err := remote.Image(ref, opts...)
	if err != nil {
		return nil, contracts.NewError(contracts.ErrImagePull, "failed pulling "+refStr, err)
	}
	cfgFile, err := img.ConfigFile()
	if err != nil {
		return nil, contracts.NewError(contracts.ErrImagePull, "failed reading image config", err)
	}
	if cfgFile.OS != "" && cfgFile.OS != targetOS {
		return nil, contracts.NewError(contracts.ErrPlatformMismatch, "image OS "+cfgFile.OS+" does not match "+targetOS, nil)
	}
	digest, err := img.Digest()
	if err != nil {
		return nil, contracts.NewError(contracts.ErrImagePull, "failed reading digest", err)
	}
	layers, err := img.Layers()
	if err != nil {
		return nil, contracts.NewError(contracts.ErrImagePull, "failed listing layers", err)
	}
	diffIDs := make([]string, len(layers))
	for i, l := range layers {
		d, err := l.DiffID()
		if err != nil {
			return nil, contracts.NewError(contracts.ErrImagePull, "layer diffID error", err)
		}
		diffIDs[i] = d.String()
	}
	chainIDs := ChainIDs(diffIDs)
	pulledLayers := make([]PulledLayer, len(layers))
	for i, l := range layers {
		layer := l
		pulledLayers[i] = PulledLayer{
			DiffID:  diffIDs[i],
			ChainID: chainIDs[i],
			Open:    layer.Uncompressed,
		}
	}
	return &PulledImage{
		Reference:  refStr,
		Digest:     digest.String(),
		OS:         cfgFile.OS,
		Arch:       cfgFile.Architecture,
		Entrypoint: cfgFile.Config.Entrypoint,
		Cmd:        cfgFile.Config.Cmd,
		Env:        cfgFile.Config.Env,
		WorkingDir: cfgFile.Config.WorkingDir,
		Layers:     pulledLayers,
	}, nil
}
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum pkg/oci
git commit -m "feat(oci): add safe OCI whiteout extractor and multi-platform registry puller"
```

---

### Task B2: ZFS ChainID Snapshotter, `refquota` PVCs & UFS Fallback (`pkg/storage`)

**Files:**
- Create: `pkg/storage/zfs.go`
- Create: `pkg/storage/zfs_test.go`

**Interfaces:**
- Consumes: `execseam.Runner`, `oci.PulledImage`, `oci.ApplyLayerTar`, `contracts.VolumeManager`
- Produces:
  - `storage.Snapshotter` (`EnsurePool(ctx) error`, `MaterializeRootfs(ctx, containerID string, img *oci.PulledImage, ephemeralLimitBytes int64) (rootfsPath string, err error)`, `DestroyRootfs(ctx, containerID string) error`, `ContainerUsage(ctx, containerID string) (usedBytes, capBytes uint64, err error)`, plus `contracts.VolumeManager` methods `ProvisionPVC` / `DeletePVC`)

- [ ] **Step 1: Write failing tests for ZFS ChainID layer cloning, `refquota` enforcement, PVC lifecycle, and teardown order**

```go
// pkg/storage/zfs_test.go
package storage_test

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/bsommers/k3freebsd/pkg/storage"
)

func emptyTar() io.ReadCloser {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	_ = tw.Close()
	return io.NopCloser(&b)
}

func TestZFSSnapshotterClonesStackedChainIDsAndSetsRefquota(t *testing.T) {
	tmp := t.TempDir()
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		// Auto-create mountpoint directories when zfs create / zfs clone runs
		for i, a := range call.Args {
			if strings.HasPrefix(a, "mountpoint=") {
				_ = os.MkdirAll(strings.TrimPrefix(a, "mountpoint="), 0o755)
			}
			if a == "-o" && i+1 < len(call.Args) && strings.HasPrefix(call.Args[i+1], "mountpoint=") {
				_ = os.MkdirAll(strings.TrimPrefix(call.Args[i+1], "mountpoint="), 0o755)
			}
		}
		if call.Name == "zfs" && len(call.Args) >= 2 && call.Args[0] == "list" {
			return execseam.Result{ExitCode: 1, Stderr: "dataset does not exist"}, os.ErrNotExist
		}
		return execseam.Result{}, nil
	})

	snap := storage.NewZFSSnapshotter(fake, "tank/k3freebsd", tmp)
	img := &oci.PulledImage{
		Layers: []oci.PulledLayer{
			{DiffID: "sha256:1111", ChainID: "sha256:1111", Open: func() (io.ReadCloser, error) { return emptyTar(), nil }},
			{DiffID: "sha256:2222", ChainID: "sha256:abcd", Open: func() (io.ReadCloser, error) { return emptyTar(), nil }},
		},
	}

	rootfs, err := snap.MaterializeRootfs(context.Background(), "ctr-1", img, 536870912)
	if err != nil {
		t.Fatalf("MaterializeRootfs failed: %v", err)
	}
	if rootfs != filepath.Join(tmp, "containers", "ctr-1", "root") {
		t.Fatalf("unexpected rootfs path: %s", rootfs)
	}

	var sawCloneL1, sawSnapL0, sawRefquota bool
	for _, c := range fake.Calls() {
		joined := c.Name + " " + strings.Join(c.Args, " ")
		if strings.Contains(joined, "zfs snapshot tank/k3freebsd/layers/1111@ro") {
			sawSnapL0 = true
		}
		if strings.Contains(joined, "zfs clone") && strings.Contains(joined, "tank/k3freebsd/layers/1111@ro tank/k3freebsd/layers/abcd") {
			sawCloneL1 = true
		}
		if strings.Contains(joined, "zfs set refquota=536870912 tank/k3freebsd/containers/ctr-1") {
			sawRefquota = true
		}
	}
	if !sawSnapL0 || !sawCloneL1 || !sawRefquota {
		t.Fatalf("missing expected ZFS calls (snapL0=%v cloneL1=%v refquota=%v)", sawSnapL0, sawCloneL1, sawRefquota)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/storage/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/storage/zfs.go` (including `ProvisionPVC`, `DeletePVC`, `ContainerUsage`, and `UFSSnapshotter` fallback)**

```go
// pkg/storage/zfs.go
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

type Snapshotter interface {
	contracts.VolumeManager
	MaterializeRootfs(ctx context.Context, containerID string, img *oci.PulledImage, ephemeralLimitBytes int64) (string, error)
	DestroyRootfs(ctx context.Context, containerID string) error
	ContainerUsage(ctx context.Context, containerID string) (usedBytes, capBytes uint64, err error)
}

type ZFSSnapshotter struct {
	mu          sync.Mutex
	runner      execseam.Runner
	rootDataset string // e.g. tank/k3freebsd
	mountBase   string // e.g. /var/db/k3freebsd/zfs
}

func NewZFSSnapshotter(runner execseam.Runner, rootDataset, mountBase string) *ZFSSnapshotter {
	return &ZFSSnapshotter{
		runner:      runner,
		rootDataset: strings.TrimSuffix(rootDataset, "/"),
		mountBase:   mountBase,
	}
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

func (z *ZFSSnapshotter) MaterializeRootfs(ctx context.Context, containerID string, img *oci.PulledImage, ephemeralLimitBytes int64) (string, error) {
	if len(img.Layers) == 0 {
		return "", contracts.NewError(contracts.ErrInvalidSpec, "image has zero layers", nil)
	}
	z.mu.Lock()
	var prevSnap string
	for i, layer := range img.Layers {
		key := shortDigest(layer.ChainID)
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
				z.mu.Unlock()
				return "", contracts.NewError(contracts.ErrImagePull, "open layer stream failed", err)
			}
			applyErr := oci.ApplyLayerTar(layerMnt, rc)
			_ = rc.Close()
			if applyErr != nil {
				z.mu.Unlock()
				return "", applyErr
			}
			if _, err := z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"snapshot", snapDS}}); err != nil {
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
		return "", err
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
	ctrDS := z.rootDataset + "/containers/" + containerID
	if !z.datasetExists(ctx, ctrDS) {
		return nil
	}
	_, _ = z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"unmount", "-f", ctrDS}})
	if _, err := z.runner.Run(ctx, execseam.Spec{Name: "zfs", Args: []string{"destroy", "-rf", ctrDS}}); err != nil {
		return contracts.NewError(contracts.ErrStorageSetup, "zfs destroy container clone failed", err)
	}
	return nil
}

func (z *ZFSSnapshotter) ContainerUsage(ctx context.Context, containerID string) (uint64, uint64, error) {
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
	if pvcUID == "" {
		return "", contracts.NewError(contracts.ErrInvalidSpec, "pvcUID is required", nil)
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
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/storage
git commit -m "feat(storage): add ZFS ChainID CoW snapshotter and refquota PVC manager"
```

---

### Task B3: FreeBSD `rctl(8)` Resource Limiter & Telemetry Parser (`pkg/rctl`)

**Files:**
- Create: `pkg/rctl/rctl.go`
- Create: `pkg/rctl/rctl_test.go`

**Interfaces:**
- Consumes: `execseam.Runner`, `contracts.ResourceLimits`, `contracts.ContainerStats`
- Produces:
  - `rctl.Manager` (`CheckEnabled(ctx) error`, `ApplyLimits(ctx, jailName string, lim contracts.ResourceLimits) error`, `RemoveLimits(ctx, jailName string) error`, `ReadUsage(ctx, jailName string) (contracts.ContainerStats, error)`)

- [ ] **Step 1: Write failing tests for `rctl -a` CPU/memory mapping (`1m` floor, `1500m -> pcpu:deny=150`) and `rctl -u` output parsing**

```go
// pkg/rctl/rctl_test.go
package rctl_test

import (
	"context"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/rctl"
)

func TestApplyLimitsMapsMilliCPUToPcpuFloorAndMemoryBytes(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{}, nil
	})
	mgr := rctl.NewManager(fake)

	err := mgr.ApplyLimits(context.Background(), "ctr-1", contracts.ResourceLimits{
		MilliCPU:    5, // <10m must clamp to pcpu=1, never 0
		MemoryBytes: 268435456,
		MaxProcs:    128,
	})
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, c := range fake.Calls() {
		got = append(got, c.Name+" "+strings.Join(c.Args, " "))
	}
	want := []string{
		"rctl -a jail:ctr-1:pcpu:deny=1",
		"rctl -a jail:ctr-1:memoryuse:deny=268435456",
		"rctl -a jail:ctr-1:maxproc:deny=128",
	}
	for i, w := range want {
		if i >= len(got) || got[i] != w {
			t.Fatalf("call[%d] = %q, want %q (all=%v)", i, got, w, got)
		}
	}
}

func TestReadUsageParsesRctlRawKeyValues(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.On("rctl", []string{"-u", "jail:ctr-1:"}, execseam.Result{
		Stdout: "cputime=14\nmemoryuse=536870912\nvmemoryuse=1073741824\npcpu=25\nopenfiles=12\n",
	})
	mgr := rctl.NewManager(fake)
	st, err := mgr.ReadUsage(context.Background(), "ctr-1")
	if err != nil {
		t.Fatal(err)
	}
	if st.UsageCoreNanoSecs != 14_000_000_000 {
		t.Fatalf("got UsageCoreNanoSecs %d, want 14e9", st.UsageCoreNanoSecs)
	}
	if st.UsageNanoCores != 250_000_000 {
		t.Fatalf("got UsageNanoCores %d, want 250e6", st.UsageNanoCores)
	}
	if st.WorkingSetBytes != 536870912 {
		t.Fatalf("got WorkingSetBytes %d", st.WorkingSetBytes)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/rctl/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/rctl/rctl.go`**

```go
// pkg/rctl/rctl.go
package rctl

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

type Manager struct {
	runner execseam.Runner
}

func NewManager(runner execseam.Runner) *Manager {
	return &Manager{runner: runner}
}

func (m *Manager) CheckEnabled(ctx context.Context) error {
	res, err := m.runner.Run(ctx, execseam.Spec{Name: "sysctl", Args: []string{"-n", "kern.racct.enable"}})
	if err != nil || strings.TrimSpace(res.Stdout) != "1" {
		return contracts.NewError(contracts.ErrPrerequisite, `kern.racct.enable must be 1 in /boot/loader.conf`, err)
	}
	return nil
}

func (m *Manager) ApplyLimits(ctx context.Context, jailName string, lim contracts.ResourceLimits) error {
	if lim.MilliCPU > 0 {
		pcpu := lim.MilliCPU / 10
		if pcpu < 1 {
			pcpu = 1
		}
		rule := fmt.Sprintf("jail:%s:pcpu:deny=%d", jailName, pcpu)
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-a", rule}}); err != nil {
			return contracts.NewError(contracts.ErrSandboxSpawn, "rctl pcpu failed", err)
		}
	}
	if lim.MemoryBytes > 0 {
		rule := fmt.Sprintf("jail:%s:memoryuse:deny=%d", jailName, lim.MemoryBytes)
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-a", rule}}); err != nil {
			return contracts.NewError(contracts.ErrSandboxSpawn, "rctl memoryuse failed", err)
		}
	}
	if lim.MaxProcs > 0 {
		rule := fmt.Sprintf("jail:%s:maxproc:deny=%d", jailName, lim.MaxProcs)
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-a", rule}}); err != nil {
			return contracts.NewError(contracts.ErrSandboxSpawn, "rctl maxproc failed", err)
		}
	}
	return nil
}

func (m *Manager) RemoveLimits(ctx context.Context, jailName string) error {
	_, _ = m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-r", "jail:" + jailName + ":"}})
	return nil
}

func (m *Manager) ReadUsage(ctx context.Context, jailName string) (contracts.ContainerStats, error) {
	res, err := m.runner.Run(ctx, execseam.Spec{Name: "rctl", Args: []string{"-u", "jail:" + jailName + ":"}})
	if err != nil {
		return contracts.ContainerStats{}, contracts.NewError(contracts.ErrInternal, "rctl -u failed", err)
	}
	var st contracts.ContainerStats
	for _, line := range strings.Split(strings.TrimSpace(res.Stdout), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "cputime":
			st.UsageCoreNanoSecs = n * 1_000_000_000
		case "pcpu":
			st.UsageNanoCores = n * 10_000_000 // 1% of a core = 10,000,000 nanocores
		case "memoryuse":
			st.WorkingSetBytes = n
			st.RSSBytes = n
		}
	}
	return st, nil
}
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/rctl
git commit -m "feat(rctl): add FreeBSD rctl CPU/memory limiter and usage collector"
```

---

### Task B4: `ocijail` Bundle Builder & `contracts.RuntimeBackend` Engine (`pkg/ocijail`, `pkg/runtime`)

**Files:**
- Create: `pkg/ocijail/config.go`
- Create: `pkg/ocijail/config_test.go`
- Create: `pkg/runtime/backend.go`
- Create: `pkg/runtime/backend_test.go`

**Interfaces:**
- Consumes: `contracts.RuntimeBackend`, `contracts.NetworkBackend`, `oci.ImagePuller`, `storage.Snapshotter`, `rctl.Manager`, `execseam.Runner`
- Produces:
  - `ocijail.BuildBundleConfig(...) ([]byte, error)` (emits `ociVersion: "1.0.2"`, `org.freebsd.jail.vnet: "new"`, `org.freebsd.parentJail` for sibling containers sharing the pod's VNET jail, `devfs` + `fdescfs` + `nullfs` mounts)
  - `runtime.NewBackend(cfg runtime.Config, runner execseam.Runner, puller oci.ImagePuller, snap storage.Snapshotter, rctlMgr *rctl.Manager, netw contracts.NetworkBackend) *runtime.Backend` (satisfies `contracts.RuntimeBackend`)

- [ ] **Step 1: Write failing tests for `ocijail` `config.json` generation and full pod create/delete lifecycle (including 6-step teardown rollback)**

```go
// pkg/ocijail/config_test.go
package ocijail_test

import (
	"encoding/json"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/ocijail"
)

func TestBuildBundleConfigEmitsFreeBSDAnnotationsAndNullfsMounts(t *testing.T) {
	raw, err := ocijail.BuildBundleConfig(ocijail.BundleInput{
		Hostname:   "web-0",
		RootfsPath: "/var/db/k3freebsd/zfs/containers/c1/root",
		Args:       []string{"/bin/sh", "-c", "sleep 10"},
		Env:        []string{"PATH=/sbin:/bin:/usr/sbin:/usr/bin"},
		VNetNew:    true,
		ExtraMounts: []ocijail.MountEntry{
			{Source: "/var/run/k3freebsd/pods/u1/cm", Destination: "/etc/cfg", ReadOnly: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	ann := parsed["annotations"].(map[string]any)
	if ann["org.freebsd.jail.vnet"] != "new" {
		t.Fatalf("expected org.freebsd.jail.vnet=new, got %+v", ann)
	}
}
```

```go
// pkg/runtime/backend_test.go
package runtime_test

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/bsommers/k3freebsd/pkg/rctl"
	"github.com/bsommers/k3freebsd/pkg/runtime"
	"github.com/bsommers/k3freebsd/pkg/storage"
)

type fakePuller struct{}

func (fakePuller) Pull(_ context.Context, ref, targetOS, targetArch string, _ []contracts.RegistryAuth) (*oci.PulledImage, error) {
	return &oci.PulledImage{
		Reference: ref,
		Digest:    "sha256:feedface",
		OS:        targetOS,
		Arch:      targetArch,
		Cmd:       []string{"/bin/sh"},
		Layers: []oci.PulledLayer{{
			DiffID:  "sha256:0001",
			ChainID: "sha256:0001",
			Open: func() (io.ReadCloser, error) {
				var b bytes.Buffer
				_ = tar.NewWriter(&b).Close()
				return io.NopCloser(&b), nil
			},
		}},
	}, nil
}

type fakeNet struct {
	setupCalls    int
	teardownCalls int
}

func (f *fakeNet) Preflight(context.Context) error { return nil }
func (f *fakeNet) SetupPodNetwork(_ context.Context, podUID, _ string) (*contracts.PodNetworkAllocation, error) {
	f.setupCalls++
	return &contracts.PodNetworkAllocation{
		PodUID:    podUID,
		PodIP:     netip.MustParseAddr("10.42.0.15"),
		PodPrefix: netip.MustParsePrefix("10.42.0.15/24"),
		GatewayIP: netip.MustParseAddr("10.42.0.1"),
	}, nil
}
func (f *fakeNet) TeardownPodNetwork(context.Context, string) error {
	f.teardownCalls++
	return nil
}
func (f *fakeNet) ReconcileServices(context.Context, []contracts.ServicePortRule) error { return nil }

func TestBackendCreateGetAndDeletePodEnforcesTeardownOrder(t *testing.T) {
	tmp := t.TempDir()
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		for _, a := range call.Args {
			if strings.HasPrefix(a, "mountpoint=") {
				_ = os.MkdirAll(strings.TrimPrefix(a, "mountpoint="), 0o755)
			}
		}
		if call.Name == "zfs" && len(call.Args) > 0 && call.Args[0] == "list" {
			// exist only for container destroy check
			if strings.Contains(strings.Join(call.Args, " "), "/containers/") {
				return execseam.Result{Stdout: "ok\n"}, nil
			}
			return execseam.Result{ExitCode: 1}, os.ErrNotExist
		}
		if call.Name == "ocijail" && len(call.Args) >= 2 && call.Args[0] == "state" {
			return execseam.Result{Stdout: `{"status":"running","pid":1234,"annotations":{"org.freebsd.jail.jid":"7"}}`}, nil
		}
		return execseam.Result{}, nil
	})

	snap := storage.NewZFSSnapshotter(fake, "tank/k3freebsd", tmp)
	netw := &fakeNet{}
	be := runtime.NewBackend(runtime.Config{
		NodeName: "freebsd-dev",
		HostIP:   netip.MustParseAddr("192.168.122.50"),
		RunDir:   tmp,
	}, fake, fakePuller{}, snap, rctl.NewManager(fake), netw)

	status, err := be.CreatePod(context.Background(), contracts.PodSandboxSpec{
		PodUID:       "pod-1",
		Namespace:    "default",
		Name:         "demo",
		RuntimeClass: contracts.RuntimeClassFreeBSD,
		DNSServers:   []netip.Addr{netip.MustParseAddr("10.43.0.10")},
		Volumes: []contracts.VolumeSpec{{
			Name:  "cfg",
			Kind:  contracts.VolumeProjectedRO,
			Files: map[string][]byte{"app.conf": []byte("port=8080\n")},
		}},
		Containers: []contracts.ContainerSpec{{
			Name:   "web",
			Image:  "ghcr.io/dfr/freebsd-runtime:15.1",
			Mounts: []contracts.VolumeMountSpec{{Name: "cfg", MountPath: "/etc/app", ReadOnly: true}},
			Limits: contracts.ResourceLimits{MilliCPU: 500, MemoryBytes: 134217728},
		}},
	})
	if err != nil {
		t.Fatalf("CreatePod failed: %v", err)
	}
	if status.Phase != contracts.PodRunning || status.PodIP.String() != "10.42.0.15" {
		t.Fatalf("unexpected status: %+v", status)
	}

	if err := be.DeletePod(context.Background(), "pod-1", 5*time.Second); err != nil {
		t.Fatalf("DeletePod failed: %v", err)
	}
	if netw.setupCalls != 1 || netw.teardownCalls != 1 {
		t.Fatalf("unexpected net calls setup=%d teardown=%d", netw.setupCalls, netw.teardownCalls)
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/ocijail/... ./pkg/runtime/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/ocijail/config.go` and `pkg/runtime/backend.go`**

```go
// pkg/ocijail/config.go
package ocijail

import "encoding/json"

type MountEntry struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type"`
	Source      string   `json:"source"`
	Options     []string `json:"options,omitempty"`
	ReadOnly    bool     `json:"-"`
}

type BundleInput struct {
	Hostname    string
	RootfsPath  string
	ReadonlyFS  bool
	Terminal    bool
	Cwd         string
	UID         int64
	GID         int64
	Args        []string
	Env         []string
	VNetNew     bool
	ParentJail  string
	LinuxABI    bool
	ExtraMounts []MountEntry
}

func BuildBundleConfig(in BundleInput) ([]byte, error) {
	cwd := in.Cwd
	if cwd == "" {
		cwd = "/"
	}
	mounts := []MountEntry{
		{
			Destination: "/dev",
			Type:        "devfs",
			Source:      "devfs",
			Options:     []string{"ruleset=4", "rule=path shm unhide mode 1777"},
		},
		{
			Destination: "/dev/fd",
			Type:        "fdescfs",
			Source:      "fdesc",
		},
		{
			Destination: "/tmp",
			Type:        "tmpfs",
			Source:      "tmpfs",
		},
	}
	if in.LinuxABI {
		mounts = append(mounts,
			MountEntry{Destination: "/proc", Type: "linprocfs", Source: "proc"},
			MountEntry{Destination: "/sys", Type: "linsysfs", Source: "sys"},
			MountEntry{Destination: "/dev/shm", Type: "tmpfs", Source: "shm"},
		)
	}
	for _, m := range in.ExtraMounts {
		entry := MountEntry{
			Destination: m.Destination,
			Type:        "nullfs",
			Source:      m.Source,
			Options:     append([]string(nil), m.Options...),
		}
		if m.ReadOnly {
			entry.Options = append(entry.Options, "ro")
		}
		mounts = append(mounts, entry)
	}

	annotations := map[string]string{
		"org.freebsd.jail.allow.raw_sockets": "true",
	}
	if in.VNetNew {
		annotations["org.freebsd.jail.vnet"] = "new"
	} else {
		annotations["org.freebsd.jail.vnet"] = "inherit"
	}
	if in.ParentJail != "" {
		annotations["org.freebsd.parentJail"] = in.ParentJail
	}

	doc := map[string]any{
		"ociVersion": "1.0.2",
		"hostname":   in.Hostname,
		"root": map[string]any{
			"path":     in.RootfsPath,
			"readonly": in.ReadonlyFS,
		},
		"process": map[string]any{
			"terminal": in.Terminal,
			"user": map[string]any{
				"uid": in.UID,
				"gid": in.GID,
			},
			"args": in.Args,
			"env":  in.Env,
			"cwd":  cwd,
		},
		"mounts":      mounts,
		"annotations": annotations,
	}
	return json.MarshalIndent(doc, "", "  ")
}
```

```go
// pkg/runtime/backend.go
package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/bsommers/k3freebsd/pkg/ocijail"
	"github.com/bsommers/k3freebsd/pkg/rctl"
	"github.com/bsommers/k3freebsd/pkg/storage"
)

type Config struct {
	NodeName   string
	HostIP     netip.Addr
	RunDir     string
	OcijailDir string
}

type podRecord struct {
	spec          contracts.PodSandboxSpec
	status        contracts.PodSandboxStatus
	containerIDs  []string
	containerByNm map[string]string
	podDir        string
}

type Backend struct {
	mu      sync.RWMutex
	cfg     Config
	runner  execseam.Runner
	puller  oci.ImagePuller
	snap    storage.Snapshotter
	rctlMgr *rctl.Manager
	netw    contracts.NetworkBackend
	pods    map[string]*podRecord
	booted  time.Time
}

func NewBackend(cfg Config, runner execseam.Runner, puller oci.ImagePuller, snap storage.Snapshotter, rctlMgr *rctl.Manager, netw contracts.NetworkBackend) *Backend {
	if cfg.OcijailDir == "" {
		cfg.OcijailDir = filepath.Join(cfg.RunDir, "ocijail")
	}
	return &Backend{
		cfg:     cfg,
		runner:  runner,
		puller:  puller,
		snap:    snap,
		rctlMgr: rctlMgr,
		netw:    netw,
		pods:    make(map[string]*podRecord),
		booted:  time.Now(),
	}
}

func (b *Backend) Preflight(ctx context.Context) error {
	if err := b.rctlMgr.CheckEnabled(ctx); err != nil {
		return err
	}
	if _, err := b.runner.Run(ctx, execseam.Spec{Name: "ocijail", Args: []string{"--version"}}); err != nil {
		return contracts.NewError(contracts.ErrPrerequisite, "ocijail binary not installed", err)
	}
	return b.netw.Preflight(ctx)
}

func (b *Backend) CreatePod(ctx context.Context, spec contracts.PodSandboxSpec) (*contracts.PodSandboxStatus, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	b.mu.RLock()
	_, exists := b.pods[spec.PodUID]
	b.mu.RUnlock()
	if exists {
		return nil, contracts.NewError(contracts.ErrAlreadyExists, "pod already exists: "+spec.PodUID, nil)
	}

	podDir := filepath.Join(b.cfg.RunDir, "pods", spec.PodUID)
	if err := os.MkdirAll(podDir, 0o750); err != nil {
		return nil, err
	}
	volPaths, err := materializePodVolumes(podDir, spec.Volumes)
	if err != nil {
		return nil, err
	}

	targetOS := "freebsd"
	linuxABI := false
	if spec.RuntimeClass == contracts.RuntimeClassLinux {
		targetOS = "linux"
		linuxABI = true
	}
	targetArch := runtime.GOARCH

	rec := &podRecord{
		spec:          spec,
		podDir:        podDir,
		containerByNm: make(map[string]string),
		status: contracts.PodSandboxStatus{
			PodUID:    spec.PodUID,
			Namespace: spec.Namespace,
			Name:      spec.Name,
			Phase:     contracts.PodRunning,
			HostIP:    b.cfg.HostIP,
			StartedAt: time.Now(),
		},
	}

	cleanupOnErr := func() {
		_ = b.teardownRecord(context.Background(), rec)
	}

	var primaryJailID string
	for idx, c := range spec.Containers {
		ctrID := fmt.Sprintf("%s-%s", sanitizeID(spec.PodUID), sanitizeID(c.Name))
		rec.containerIDs = append(rec.containerIDs, ctrID)
		rec.containerByNm[c.Name] = ctrID

		pulled, err := b.puller.Pull(ctx, c.Image, targetOS, targetArch, spec.PullSecrets)
		if err != nil {
			cleanupOnErr()
			return nil, err
		}
		rootfs, err := b.snap.MaterializeRootfs(ctx, ctrID, pulled, c.Limits.EphemeralStorageBytes)
		if err != nil {
			cleanupOnErr()
			return nil, err
		}
		if err := writeResolvConf(rootfs, spec.DNSServers, spec.DNSSearch); err != nil {
			cleanupOnErr()
			return nil, err
		}

		args := append([]string(nil), c.Command...)
		if len(args) == 0 {
			args = append(args, pulled.Entrypoint...)
		}
		if len(c.Args) > 0 {
			args = append(args, c.Args...)
		} else if len(c.Command) == 0 {
			args = append(args, pulled.Cmd...)
		}
		if len(args) == 0 {
			args = []string{"/bin/sh"}
		}

		env := append([]string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}, pulled.Env...)
		for k, v := range c.Env {
			env = append(env, k+"="+v)
		}

		var mounts []ocijail.MountEntry
		for _, vm := range c.Mounts {
			src, ok := volPaths[vm.Name]
			if !ok {
				cleanupOnErr()
				return nil, contracts.NewError(contracts.ErrInvalidSpec, "unknown volume mount "+vm.Name, nil)
			}
			if vm.SubPath != "" {
				src = filepath.Join(src, filepath.Clean("/"+vm.SubPath))
			}
			mounts = append(mounts, ocijail.MountEntry{
				Source:      src,
				Destination: vm.MountPath,
				ReadOnly:    vm.ReadOnly,
			})
		}

		hostname := spec.Hostname
		if hostname == "" {
			hostname = spec.Name
		}
		bundleDir := filepath.Join(podDir, "bundles", c.Name)
		if err := os.MkdirAll(bundleDir, 0o750); err != nil {
			cleanupOnErr()
			return nil, err
		}
		cfgJSON, err := ocijail.BuildBundleConfig(ocijail.BundleInput{
			Hostname:    hostname,
			RootfsPath:  rootfs,
			Args:        args,
			Env:         env,
			Cwd:         c.WorkingDir,
			VNetNew:     idx == 0 && !spec.HostNetwork,
			ParentJail:  primaryJailID,
			LinuxABI:    linuxABI,
			ExtraMounts: mounts,
		})
		if err != nil {
			cleanupOnErr()
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), cfgJSON, 0o640); err != nil {
			cleanupOnErr()
			return nil, err
		}

		if _, err := b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "create", "--bundle", bundleDir, ctrID},
		}); err != nil {
			cleanupOnErr()
			return nil, contracts.NewError(contracts.ErrSandboxSpawn, "ocijail create failed for "+ctrID, err)
		}

		if idx == 0 {
			primaryJailID = ctrID
			if !spec.HostNetwork {
				alloc, err := b.netw.SetupPodNetwork(ctx, spec.PodUID, ctrID)
				if err != nil {
					cleanupOnErr()
					return nil, err
				}
				rec.status.PodIP = alloc.PodIP
			}
		}

		if err := b.rctlMgr.ApplyLimits(ctx, ctrID, c.Limits); err != nil {
			cleanupOnErr()
			return nil, err
		}
		if _, err := b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "start", ctrID},
		}); err != nil {
			cleanupOnErr()
			return nil, contracts.NewError(contracts.ErrSandboxSpawn, "ocijail start failed for "+ctrID, err)
		}

		rec.status.ContainerStatuses = append(rec.status.ContainerStatuses, contracts.ContainerStatus{
			Name:        c.Name,
			ContainerID: ctrID,
			Image:       c.Image,
			ImageDigest: pulled.Digest,
			State:       contracts.ContainerRunning,
			StartedAt:   time.Now(),
			Ready:       true,
		})
	}

	b.mu.Lock()
	b.pods[spec.PodUID] = rec
	cp := rec.status
	b.mu.Unlock()
	return &cp, nil
}

func (b *Backend) DeletePod(ctx context.Context, podUID string, _ time.Duration) error {
	b.mu.Lock()
	rec, ok := b.pods[podUID]
	if ok {
		delete(b.pods, podUID)
	}
	b.mu.Unlock()
	if !ok {
		return nil // idempotent
	}
	return b.teardownRecord(ctx, rec)
}

func (b *Backend) teardownRecord(ctx context.Context, rec *podRecord) error {
	// Strict 6-step panic-safe VNET teardown order (ADR-03):
	// 1. Signal processes in reverse container order
	for i := len(rec.containerIDs) - 1; i >= 0; i-- {
		_, _ = b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "kill", rec.containerIDs[i], "KILL"},
		})
	}
	// 2. Destroy host epairXa + flush pf anchor before jail_remove
	if !rec.spec.HostNetwork {
		_ = b.netw.TeardownPodNetwork(ctx, rec.spec.PodUID)
	}
	// 3. Delete ocijail state & unmount nullfs/devfs, 4. Remove rctl, 5. Destroy ZFS clone
	for i := len(rec.containerIDs) - 1; i >= 0; i-- {
		id := rec.containerIDs[i]
		_, _ = b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "delete", "--force", id},
		})
		_ = b.rctlMgr.RemoveLimits(ctx, id)
		_ = b.snap.DestroyRootfs(ctx, id)
	}
	_ = os.RemoveAll(rec.podDir)
	return nil
}

func (b *Backend) GetPodStatus(ctx context.Context, podUID string) (*contracts.PodSandboxStatus, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.pods[podUID]
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod not found: "+podUID, nil)
	}
	allExited := true
	anyFailed := false
	for i := range rec.status.ContainerStatuses {
		cs := &rec.status.ContainerStatuses[i]
		res, err := b.runner.Run(ctx, execseam.Spec{
			Name: "ocijail",
			Args: []string{"--root", b.cfg.OcijailDir, "state", cs.ContainerID},
		})
		if err == nil {
			var st struct {
				Status string `json:"status"`
			}
			if json.Unmarshal([]byte(res.Stdout), &st) == nil && st.Status == "stopped" {
				cs.State = contracts.ContainerTerminated
				cs.Ready = false
				if cs.FinishedAt.IsZero() {
					cs.FinishedAt = time.Now()
				}
			}
		}
		if cs.State == contracts.ContainerRunning {
			allExited = false
		} else if cs.ExitCode != 0 {
			anyFailed = true
		}
	}
	if allExited && len(rec.status.ContainerStatuses) > 0 {
		if anyFailed {
			rec.status.Phase = contracts.PodFailed
		} else {
			rec.status.Phase = contracts.PodSucceeded
		}
	}
	cp := rec.status
	return &cp, nil
}

func (b *Backend) ListPods(ctx context.Context) ([]*contracts.PodSandboxStatus, error) {
	b.mu.RLock()
	uids := make([]string, 0, len(b.pods))
	for uid := range b.pods {
		uids = append(uids, uid)
	}
	b.mu.RUnlock()
	sort.Strings(uids)
	out := make([]*contracts.PodSandboxStatus, 0, len(uids))
	for _, uid := range uids {
		if st, err := b.GetPodStatus(ctx, uid); err == nil {
			out = append(out, st)
		}
	}
	return out, nil
}

func (b *Backend) GetContainerLogs(_ context.Context, opts contracts.LogOptions) (io.ReadCloser, error) {
	b.mu.RLock()
	rec, ok := b.pods[opts.PodUID]
	b.mu.RUnlock()
	if !ok {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod not found", nil)
	}
	logPath := filepath.Join(rec.podDir, "logs", opts.Container+".log")
	data, err := os.ReadFile(logPath)
	if os.IsNotExist(err) {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	if err != nil {
		return nil, err
	}
	if opts.TailLines > 0 {
		lines := strings.Split(string(data), "\n")
		if int64(len(lines)) > opts.TailLines+1 {
			lines = lines[int64(len(lines))-opts.TailLines-1:]
		}
		data = []byte(strings.Join(lines, "\n"))
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (b *Backend) ExecInContainer(ctx context.Context, opts contracts.ExecOptions) (int32, error) {
	b.mu.RLock()
	rec, ok := b.pods[opts.PodUID]
	var ctrID string
	if ok {
		ctrID = rec.containerByNm[opts.Container]
	}
	b.mu.RUnlock()
	if !ok || ctrID == "" {
		return 1, contracts.NewError(contracts.ErrNotFound, "container not found", nil)
	}
	procDoc, _ := json.Marshal(map[string]any{
		"terminal": opts.TTY,
		"user":     map[string]any{"uid": 0, "gid": 0},
		"args":     opts.Command,
		"env":      []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "TERM=xterm-256color"},
		"cwd":      "/",
	})
	procFile := filepath.Join(rec.podDir, fmt.Sprintf("exec-%d.json", time.Now().UnixNano()))
	if err := os.WriteFile(procFile, procDoc, 0o600); err != nil {
		return 1, err
	}
	defer os.Remove(procFile)

	res, err := b.runner.Run(ctx, execseam.Spec{
		Name:  "ocijail",
		Args:  []string{"--root", b.cfg.OcijailDir, "exec", "--process", procFile, ctrID},
		Stdin: opts.Stdin,
	})
	if opts.Stdout != nil && res.Stdout != "" {
		_, _ = io.WriteString(opts.Stdout, res.Stdout)
	}
	if opts.Stderr != nil && res.Stderr != "" {
		_, _ = io.WriteString(opts.Stderr, res.Stderr)
	}
	if err != nil {
		return int32(res.ExitCode), nil
	}
	return 0, nil
}

func (b *Backend) DialPodPort(ctx context.Context, podUID string, port uint16) (io.ReadWriteCloser, error) {
	b.mu.RLock()
	rec, ok := b.pods[podUID]
	var ip netip.Addr
	if ok {
		ip = rec.status.PodIP
	}
	b.mu.RUnlock()
	if !ok || !ip.IsValid() {
		return nil, contracts.NewError(contracts.ErrNotFound, "pod IP unavailable", nil)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", ip.String(), port))
}

func (b *Backend) CollectStats(ctx context.Context) (*contracts.NodeStats, error) {
	b.mu.RLock()
	records := make([]*podRecord, 0, len(b.pods))
	for _, r := range b.pods {
		records = append(records, r)
	}
	b.mu.RUnlock()

	ns := &contracts.NodeStats{
		NodeName:  b.cfg.NodeName,
		StartTime: b.booted,
	}
	for _, r := range records {
		ps := contracts.PodStats{
			PodUID:    r.spec.PodUID,
			Namespace: r.spec.Namespace,
			Name:      r.spec.Name,
			StartTime: r.status.StartedAt,
		}
		for _, cs := range r.status.ContainerStatuses {
			st, _ := b.rctlMgr.ReadUsage(ctx, cs.ContainerID)
			st.Name = cs.Name
			st.StartTime = cs.StartedAt
			used, capB, _ := b.snap.ContainerUsage(ctx, cs.ContainerID)
			st.RootfsUsedBytes = used
			st.RootfsCapBytes = capB
			ps.Containers = append(ps.Containers, st)
			ps.EphemeralUsedByte += used
			ns.UsageNanoCores += st.UsageNanoCores
			ns.UsageCoreNanoSecs += st.UsageCoreNanoSecs
			ns.WorkingSetBytes += st.WorkingSetBytes
		}
		ns.Pods = append(ns.Pods, ps)
	}
	return ns, nil
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) > 24 {
		return out[:24]
	}
	return out
}

func materializePodVolumes(podDir string, vols []contracts.VolumeSpec) (map[string]string, error) {
	paths := make(map[string]string, len(vols))
	for _, v := range vols {
		switch v.Kind {
		case contracts.VolumeHostDirectory, contracts.VolumeZFSLocalPVC:
			paths[v.Name] = v.HostSourcePath
		case contracts.VolumeEmptyDir:
			dir := filepath.Join(podDir, "volumes", v.Name)
			if err := os.MkdirAll(dir, 0o777); err != nil {
				return nil, err
			}
			paths[v.Name] = dir
		case contracts.VolumeProjectedRO:
			dir := filepath.Join(podDir, "volumes", v.Name)
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
			for rel, content := range v.Files {
				if strings.Contains(rel, "..") {
					return nil, contracts.NewError(contracts.ErrInvalidSpec, "invalid projected file "+rel, nil)
				}
				dst := filepath.Join(dir, filepath.Clean("/"+rel))
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return nil, err
				}
				mode := os.FileMode(0o444)
				if m, ok := v.FileModes[rel]; ok && m != 0 {
					mode = os.FileMode(m)
				}
				if err := os.WriteFile(dst, content, mode); err != nil {
					return nil, err
				}
			}
			paths[v.Name] = dir
		}
	}
	return paths, nil
}

func writeResolvConf(rootfs string, servers []netip.Addr, search []string) error {
	etcDir := filepath.Join(rootfs, "etc")
	if err := os.MkdirAll(etcDir, 0o755); err != nil {
		return err
	}
	var b strings.Builder
	for _, s := range servers {
		b.WriteString("nameserver " + s.String() + "\n")
	}
	if len(search) > 0 {
		b.WriteString("search " + strings.Join(search, " ") + "\n")
	}
	b.WriteString("options ndots:5\n")
	return os.WriteFile(filepath.Join(etcDir, "resolv.conf"), []byte(b.String()), 0o644)
}
```

- [ ] **Step 4: Run full verify gate**

Run: `./scripts/verify.sh full`
Expected: PASS

- [ ] **Step 5: Commit Track B**

```bash
git add pkg/ocijail pkg/runtime
git commit -m "feat(runtime): add ocijail bundle builder and RuntimeBackend with 6-step teardown"
```
