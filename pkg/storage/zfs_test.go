package storage_test

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/bsommers/k3freebsd/pkg/storage"
)

func tarWithFiles(files map[string]string) func() (io.ReadCloser, error) {
	return func() (io.ReadCloser, error) {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		for name, body := range files {
			if err := tw.WriteHeader(&tar.Header{
				Name:     name,
				Mode:     0o644,
				Size:     int64(len(body)),
				Typeflag: tar.TypeReg,
			}); err != nil {
				return nil, err
			}
			if _, err := tw.Write([]byte(body)); err != nil {
				return nil, err
			}
		}
		_ = tw.Close()
		return io.NopCloser(bytes.NewReader(b.Bytes())), nil
	}
}

func newStatefulZFSFake() (*execseam.FakeRunner, map[string]bool) {
	fake := execseam.NewFakeRunner()
	var mu sync.Mutex
	datasets := make(map[string]bool)
	pools := map[string]bool{"tank": true}

	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		mu.Lock()
		defer mu.Unlock()

		for i, a := range call.Args {
			if strings.HasPrefix(a, "mountpoint=") {
				_ = os.MkdirAll(strings.TrimPrefix(a, "mountpoint="), 0o755)
			}
			if a == "-o" && i+1 < len(call.Args) && strings.HasPrefix(call.Args[i+1], "mountpoint=") {
				_ = os.MkdirAll(strings.TrimPrefix(call.Args[i+1], "mountpoint="), 0o755)
			}
		}

		if call.Name == "zpool" && len(call.Args) >= 1 {
			switch call.Args[0] {
			case "list":
				pool := call.Args[len(call.Args)-1]
				if pools[pool] {
					return execseam.Result{Stdout: pool + "\n"}, nil
				}
				return execseam.Result{ExitCode: 1}, os.ErrNotExist
			case "create":
				pools[call.Args[1]] = true
				return execseam.Result{}, nil
			}
		}

		if call.Name == "zfs" && len(call.Args) >= 2 {
			sub := call.Args[0]
			last := call.Args[len(call.Args)-1]
			switch sub {
			case "list":
				if datasets[last] {
					return execseam.Result{Stdout: last + "\n"}, nil
				}
				return execseam.Result{ExitCode: 1, Stderr: "dataset does not exist"}, os.ErrNotExist
			case "create", "clone", "snapshot":
				datasets[last] = true
				return execseam.Result{}, nil
			case "destroy":
				delete(datasets, last)
				for k := range datasets {
					if strings.HasPrefix(k, last+"@") || strings.HasPrefix(k, last+"/") {
						delete(datasets, k)
					}
				}
				return execseam.Result{}, nil
			case "get":
				return execseam.Result{Stdout: "1048576\n536870912\n"}, nil
			case "set", "unmount":
				return execseam.Result{}, nil
			}
		}
		return execseam.Result{}, nil
	})
	return fake, datasets
}

func TestZFSSnapshotterClonesStackedChainIDsSetsRefquotaAndLifecycle(t *testing.T) {
	tmp := t.TempDir()
	fake, _ := newStatefulZFSFake()

	snap := storage.NewZFSSnapshotter(fake, "tank/k3freebsd", tmp)
	if err := snap.EnsurePool(context.Background()); err != nil {
		t.Fatalf("EnsurePool failed: %v", err)
	}

	img := &oci.PulledImage{
		Layers: []oci.PulledLayer{
			{DiffID: "sha256:1111", ChainID: "sha256:1111", Open: tarWithFiles(map[string]string{"etc/base": "1"})},
			{DiffID: "sha256:2222", ChainID: "sha256:abcd", Open: tarWithFiles(map[string]string{"etc/top": "2"})},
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

	// Usage query
	used, quota, err := snap.ContainerUsage(context.Background(), "ctr-1")
	if err != nil || used != 1048576 || quota != 536870912 {
		t.Fatalf("unexpected usage used=%d quota=%d err=%v", used, quota, err)
	}

	// PVC Provision & Idempotency & Delete
	pvcPath, err := snap.ProvisionPVC(context.Background(), "pvc-1", 1073741824)
	if err != nil || pvcPath != filepath.Join(tmp, "pvcs", "pvc-1") {
		t.Fatalf("ProvisionPVC failed: path=%q err=%v", pvcPath, err)
	}
	pvcPath2, err := snap.ProvisionPVC(context.Background(), "pvc-1", 1073741824)
	if err != nil || pvcPath2 != pvcPath {
		t.Fatalf("ProvisionPVC idempotent call failed: %v", err)
	}
	if err := snap.DeletePVC(context.Background(), "pvc-1"); err != nil {
		t.Fatalf("DeletePVC failed: %v", err)
	}
	if err := snap.DeletePVC(context.Background(), "pvc-1"); err != nil {
		t.Fatalf("second DeletePVC should be idempotent: %v", err)
	}

	// DestroyRootfs & idempotency
	if err := snap.DestroyRootfs(context.Background(), "ctr-1"); err != nil {
		t.Fatalf("DestroyRootfs failed: %v", err)
	}
	if err := snap.DestroyRootfs(context.Background(), "ctr-1"); err != nil {
		t.Fatalf("second DestroyRootfs should be idempotent: %v", err)
	}

	// Traversal rejection
	if _, err := snap.ProvisionPVC(context.Background(), "../escape", 1024); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on pvc traversal, got %v", err)
	}
	if _, err := snap.MaterializeRootfs(context.Background(), "../bad", img, 0); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on containerID traversal, got %v", err)
	}
}

func TestZFSSnapshotterSparsePoolBootstrapRollbacksAndConcurrency(t *testing.T) {
	tmp := t.TempDir()
	fake, datasets := newStatefulZFSFake()

	// Auto-bootstrap missing pool k3pool via sparse image file
	imgFile := filepath.Join(tmp, "zpool.img")
	snap := storage.NewZFSSnapshotter(fake, "k3pool/k3freebsd", filepath.Join(tmp, "zfs")).
		WithSparsePool(imgFile, 1024*1024)
	if err := snap.EnsurePool(context.Background()); err != nil {
		t.Fatalf("EnsurePool sparse bootstrap failed: %v", err)
	}
	if st, err := os.Stat(imgFile); err != nil || st.Size() != 1024*1024 {
		t.Fatalf("expected sparse image of 1MiB, got %+v err=%v", st, err)
	}

	// Rollback when refquota fails
	fake.OnFunc("zfs", []string{"set", "refquota=999", "k3pool/k3freebsd/containers/fail-quota"}, func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{ExitCode: 1, Stderr: "out of space"}, errors.New("zfs set failed")
	})
	goodImg := &oci.PulledImage{
		Layers: []oci.PulledLayer{
			{DiffID: "sha256:aaaa", ChainID: "sha256:aaaa", Open: tarWithFiles(map[string]string{"f": "ok"})},
		},
	}
	if _, err := snap.MaterializeRootfs(context.Background(), "fail-quota", goodImg, 999); !contracts.HasCode(err, contracts.ErrStorageSetup) {
		t.Fatalf("expected ErrStorageSetup on refquota error, got %v", err)
	}
	if datasets["k3pool/k3freebsd/containers/fail-quota"] {
		t.Fatal("expected container dataset destroyed on refquota rollback")
	}

	// Rollback when layer tar has traversal attack
	badImg := &oci.PulledImage{
		Layers: []oci.PulledLayer{
			{
				DiffID:  "sha256:evil",
				ChainID: "sha256:evil",
				Open:    tarWithFiles(map[string]string{"../../escape": "pwn"}),
			},
		},
	}
	if _, err := snap.MaterializeRootfs(context.Background(), "evil-ctr", badImg, 0); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on bad tar layer, got %v", err)
	}
	if datasets["k3pool/k3freebsd/layers/evil"] {
		t.Fatal("expected failed layer dataset rolled back")
	}

	// Concurrency test: 12 goroutines materializing containers from shared 2-layer image simultaneously
	sharedImg := &oci.PulledImage{
		Layers: []oci.PulledLayer{
			{DiffID: "sha256:c001", ChainID: "sha256:c001", Open: tarWithFiles(map[string]string{"bin/app": "v1"})},
			{DiffID: "sha256:c002", ChainID: "sha256:c002", Open: tarWithFiles(map[string]string{"etc/cfg": "v2"})},
		},
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("conc-%d", idx)
			if _, err := snap.MaterializeRootfs(context.Background(), id, sharedImg, 4096); err != nil {
				errCh <- err
				return
			}
			if err := snap.DestroyRootfs(context.Background(), id); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent MaterializeRootfs/DestroyRootfs error: %v", err)
	}
}

func TestUFSSnapshotterFallbackAndAutoSelect(t *testing.T) {
	tmp := t.TempDir()
	// Fake runner where ZFS/zpool always fails -> SelectSnapshotter("auto") must seamlessly fall back to UFS
	noZFS := execseam.NewFakeRunner()
	noZFS.SetFallback(func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{ExitCode: 1, Stderr: "zfs module not loaded"}, errors.New("no zfs")
	})

	snap, err := storage.SelectSnapshotter(context.Background(), noZFS, "auto", "tank/k3freebsd", tmp, 0)
	if err != nil {
		t.Fatalf("SelectSnapshotter auto fallback failed: %v", err)
	}
	if _, ok := snap.(*storage.UFSSnapshotter); !ok {
		t.Fatalf("expected *storage.UFSSnapshotter on ZFS unavailability, got %T", snap)
	}

	if _, err := storage.SelectSnapshotter(context.Background(), noZFS, "bogus", "", tmp, 0); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on unknown driver, got %v", err)
	}

	img := &oci.PulledImage{
		Layers: []oci.PulledLayer{
			{DiffID: "sha256:u1", ChainID: "sha256:u1", Open: tarWithFiles(map[string]string{"etc/a.txt": "hello", "etc/old.txt": "bye"})},
			{DiffID: "sha256:u2", ChainID: "sha256:u2", Open: tarWithFiles(map[string]string{"etc/.wh.old.txt": "", "etc/b.txt": "world!"})},
		},
	}

	rootfs1, err := snap.MaterializeRootfs(context.Background(), "ufs-ctr-1", img, 1024*1024)
	if err != nil {
		t.Fatalf("UFS MaterializeRootfs failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rootfs1, "etc/old.txt")); !os.IsNotExist(err) {
		t.Fatal("expected whiteout applied in UFS layer stack")
	}
	if b, err := os.ReadFile(filepath.Join(rootfs1, "etc/b.txt")); err != nil || string(b) != "world!" {
		t.Fatalf("unexpected etc/b.txt: %q err=%v", string(b), err)
	}

	// Mutating container 1 rootfs must not pollute cached layers for container 2
	if err := os.WriteFile(filepath.Join(rootfs1, "etc/b.txt"), []byte("mutated"), 0o644); err != nil {
		t.Fatal(err)
	}
	rootfs2, err := snap.MaterializeRootfs(context.Background(), "ufs-ctr-2", img, 2048)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(rootfs2, "etc/b.txt")); err != nil || string(b) != "world!" {
		t.Fatalf("UFS layer cache polluted by container 1 write: got %q", string(b))
	}

	used, quota, err := snap.ContainerUsage(context.Background(), "ufs-ctr-2")
	if err != nil || used == 0 || quota != 2048 {
		t.Fatalf("unexpected UFS usage used=%d quota=%d err=%v", used, quota, err)
	}

	pvcDir, err := snap.ProvisionPVC(context.Background(), "ufs-pvc-1", 4096)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pvcDir); err != nil {
		t.Fatalf("expected UFS PVC dir created: %v", err)
	}
	if err := snap.DeletePVC(context.Background(), "ufs-pvc-1"); err != nil {
		t.Fatal(err)
	}
	if err := snap.DestroyRootfs(context.Background(), "ufs-ctr-1"); err != nil {
		t.Fatal(err)
	}
	if err := snap.DestroyRootfs(context.Background(), "ufs-ctr-2"); err != nil {
		t.Fatal(err)
	}

	// Explicit "ufs" and "zfs" branches in SelectSnapshotter + symlink preservation in UFS copyTree
	ufsExplicit, err := storage.SelectSnapshotter(context.Background(), noZFS, "ufs", "", tmp, 0)
	if err != nil {
		t.Fatalf("SelectSnapshotter(ufs) failed: %v", err)
	}
	symLayer := func() (io.ReadCloser, error) {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		_ = tw.WriteHeader(&tar.Header{Name: "bin/", Mode: 0o755, Typeflag: tar.TypeDir})
		_ = tw.WriteHeader(&tar.Header{Name: "bin/sh", Mode: 0o755, Size: 2, Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte("ok"))
		_ = tw.WriteHeader(&tar.Header{Name: "bin/ash", Mode: 0o777, Typeflag: tar.TypeSymlink, Linkname: "sh"})
		_ = tw.Close()
		return io.NopCloser(bytes.NewReader(b.Bytes())), nil
	}
	symImg := &oci.PulledImage{
		Layers: []oci.PulledLayer{
			{DiffID: "sha256:s1", ChainID: "sha256:s1", Open: symLayer},
			{DiffID: "sha256:s2", ChainID: "sha256:s2", Open: tarWithFiles(map[string]string{"etc/ver": "15.1"})},
		},
	}
	symRoot, err := ufsExplicit.MaterializeRootfs(context.Background(), "ufs-sym", symImg, 0)
	if err != nil {
		t.Fatalf("UFS symlink MaterializeRootfs failed: %v", err)
	}
	if link, err := os.Readlink(filepath.Join(symRoot, "bin/ash")); err != nil || link != "sh" {
		t.Fatalf("expected symlink bin/ash -> sh, got %q err=%v", link, err)
	}
	_ = ufsExplicit.DestroyRootfs(context.Background(), "ufs-sym")
	if _, _, err := ufsExplicit.ContainerUsage(context.Background(), "ufs-sym"); !contracts.HasCode(err, contracts.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after DestroyRootfs, got %v", err)
	}

	zfsFake, _ := newStatefulZFSFake()
	if _, err := storage.SelectSnapshotter(context.Background(), zfsFake, "zfs", "k3pool/k3freebsd", filepath.Join(tmp, "zfs-sel"), 1024*1024); err != nil {
		t.Fatalf("SelectSnapshotter(zfs) with sparse pool failed: %v", err)
	}
}
