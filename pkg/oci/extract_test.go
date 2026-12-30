package oci_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/oci"
)

type tarEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
}

func makeTar(t *testing.T, entries []tarEntry) *bytes.Buffer {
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
		if e.typeflag == tar.TypeDir || e.typeflag == tar.TypeSymlink || e.typeflag == tar.TypeLink {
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
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf
}

func TestChainIDFollowsOCISpec(t *testing.T) {
	if got := oci.ChainIDs(nil); got != nil {
		t.Fatalf("expected nil for empty input, got %v", got)
	}
	if got := oci.ChainID(nil); got != "" {
		t.Fatalf("expected empty ChainID, got %q", got)
	}

	d0 := "sha256:aaa"
	d1 := "sha256:bbb"
	sum := sha256.Sum256([]byte(d0 + " " + d1))
	want1 := "sha256:" + hex.EncodeToString(sum[:])

	chains := oci.ChainIDs([]string{d0, d1})
	if len(chains) != 2 || chains[0] != d0 || chains[1] != want1 {
		t.Fatalf("unexpected chain IDs: got %+v, want [%s %s]", chains, d0, want1)
	}
	if top := oci.ChainID([]string{d0, d1}); top != want1 {
		t.Fatalf("ChainID() = %q, want %q", top, want1)
	}
}

func TestApplyLayerTarProcessesWhiteoutsLinksAndRootDotDir(t *testing.T) {
	root := t.TempDir()

	// Base layer with ./ root dir, files, symlink, and hardlink
	l0 := makeTar(t, []tarEntry{
		{"./", tar.TypeDir, "", ""},
		{"etc/", tar.TypeDir, "", ""},
		{"etc/old.conf", tar.TypeReg, "v1", ""},
		{"etc/keep.conf", tar.TypeReg, "keep", ""},
		{"etc/keep.link", tar.TypeLink, "", "etc/keep.conf"},
		{"etc/keep.sym", tar.TypeSymlink, "", "keep.conf"},
		{"var/cache/", tar.TypeDir, "", ""},
		{"var/cache/stale", tar.TypeReg, "old", ""},
	})
	if err := oci.ApplyLayerTar(root, l0); err != nil {
		t.Fatalf("base layer failed: %v", err)
	}

	// Upper layer removes old.conf via .wh.old.conf and clears /var/cache via .wh..wh..opq
	l1 := makeTar(t, []tarEntry{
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
	for _, p := range []string{"etc/keep.conf", "etc/keep.link", "etc/keep.sym"} {
		data, err := os.ReadFile(filepath.Join(root, p))
		if err != nil || string(data) != "keep" {
			t.Fatalf("expected %s=keep, got %q err=%v", p, string(data), err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "var/cache/stale")); !os.IsNotExist(err) {
		t.Fatal("expected var/cache/stale wiped by opaque whiteout")
	}
	if data, err := os.ReadFile(filepath.Join(root, "var/cache/fresh")); err != nil || string(data) != "new" {
		t.Fatalf("expected var/cache/fresh=new, got %q err=%v", string(data), err)
	}
}

func TestApplyLayerTarBlocksAdversarialTraversalsAndSymlinkEscapes(t *testing.T) {
	cases := []struct {
		name    string
		entries []tarEntry
	}{
		{
			name:    "dot-dot path traversal",
			entries: []tarEntry{{"../../escape", tar.TypeReg, "pwn", ""}},
		},
		{
			name:    "nested dot-dot path traversal",
			entries: []tarEntry{{"a/b/../../../escape", tar.TypeReg, "pwn", ""}},
		},
		{
			name:    "absolute symlink target escaping root",
			entries: []tarEntry{{"etc/passwd", tar.TypeSymlink, "", "/../../etc/passwd"}},
		},
		{
			name:    "relative symlink escaping root",
			entries: []tarEntry{{"etc/escape", tar.TypeSymlink, "", "../../outside"}},
		},
		{
			name:    "hardlink escaping root",
			entries: []tarEntry{{"etc/hlink", tar.TypeLink, "", "../../etc/shadow"}},
		},
		{
			name: "write traversing intermediate symlink",
			entries: []tarEntry{
				{"real/", tar.TypeDir, "", ""},
				{"pivot", tar.TypeSymlink, "", "real"},
				{"pivot/secret", tar.TypeReg, "blocked", ""},
			},
		},
		{
			name:    "non-dir root overwrite",
			entries: []tarEntry{{".", tar.TypeReg, "bad", ""}},
		},
		{
			name:    "malformed whiteout dot-dot",
			entries: []tarEntry{{"etc/.wh...", tar.TypeReg, "", ""}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			buf := makeTar(t, tc.entries)
			err := oci.ApplyLayerTar(root, buf)
			if !contracts.HasCode(err, contracts.ErrInvalidSpec) {
				t.Fatalf("expected ErrInvalidSpec for %s, got %v", tc.name, err)
			}
		})
	}

	// Corrupt tar stream must return ErrStorageSetup
	if err := oci.ApplyLayerTar(t.TempDir(), bytes.NewBufferString("not-a-valid-tar-header-at-all")); !contracts.HasCode(err, contracts.ErrStorageSetup) {
		t.Fatalf("expected ErrStorageSetup on corrupt tar, got %v", err)
	}
}
