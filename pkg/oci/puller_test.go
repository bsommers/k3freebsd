package oci_test

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/oci"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func buildTestImage(t *testing.T, osName, arch string) v1.Image {
	t.Helper()
	mkLayer := func(file, content string) v1.Layer {
		var b bytes.Buffer
		tw := tar.NewWriter(&b)
		if err := tw.WriteHeader(&tar.Header{Name: file, Mode: 0o644, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
		_ = tw.Close()
		raw := b.Bytes()
		l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(raw)), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	img, err := mutate.AppendLayers(empty.Image, mkLayer("bin/hello", "layer1"), mkLayer("etc/app.conf", "layer2"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg.OS = osName
	cfg.Architecture = arch
	cfg.Config.Entrypoint = []string{"/bin/sh"}
	cfg.Config.Cmd = []string{"-c", "echo hi"}
	cfg.Config.Env = []string{"FOO=bar"}
	cfg.Config.WorkingDir = "/app"
	img, err = mutate.ConfigFile(img, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func TestRegistryPullerPullsLayersHandlesAuthAndPlatformMismatch(t *testing.T) {
	regHandler := registry.New()
	var gotAuthHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Authorization"); a != "" {
			gotAuthHeader = a
		}
		regHandler.ServeHTTP(w, r)
	}))
	defer srv.Close()

	host := strings.TrimPrefix(srv.URL, "http://")
	refStr := host + "/k3freebsd/freebsd-runtime:15.1"
	ref, err := name.ParseReference(refStr, name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	img := buildTestImage(t, "freebsd", "amd64")
	if err := remote.Write(ref, img); err != nil {
		t.Fatal(err)
	}

	puller := oci.NewRegistryPullerWithOptions([]name.Option{name.Insecure})

	// 1. Valid pull with base64 Auth pull secret
	b64 := base64.StdEncoding.EncodeToString([]byte("user1:pass1"))
	pulled, err := puller.Pull(context.Background(), refStr, "freebsd", "amd64", []contracts.RegistryAuth{
		{Server: "https://" + host, Auth: b64},
	})
	if err != nil {
		t.Fatalf("Pull failed: %v", err)
	}
	if gotAuthHeader == "" {
		t.Fatal("expected Authorization header sent to registry")
	}
	if pulled.OS != "freebsd" || pulled.Arch != "amd64" || len(pulled.Layers) != 2 {
		t.Fatalf("unexpected pulled image metadata: %+v", pulled)
	}
	if pulled.Layers[1].ChainID == pulled.Layers[1].DiffID {
		t.Fatal("expected layer[1] ChainID to combine parent ChainID and DiffID")
	}
	dir := t.TempDir()
	for _, l := range pulled.Layers {
		rc, err := l.Open()
		if err != nil {
			t.Fatal(err)
		}
		if err := oci.ApplyLayerTar(dir, rc); err != nil {
			_ = rc.Close()
			t.Fatal(err)
		}
		_ = rc.Close()
	}

	// 2. Platform OS mismatch
	if _, err := puller.Pull(context.Background(), refStr, "linux", "amd64", nil); !contracts.HasCode(err, contracts.ErrPlatformMismatch) {
		t.Fatalf("expected ErrPlatformMismatch on OS mismatch, got %v", err)
	}

	// 3. Platform arch mismatch
	if _, err := puller.Pull(context.Background(), refStr, "freebsd", "arm64", nil); !contracts.HasCode(err, contracts.ErrPlatformMismatch) {
		t.Fatalf("expected ErrPlatformMismatch on arch mismatch, got %v", err)
	}

	// 4. Invalid image reference
	defPuller := oci.NewRegistryPuller()
	if _, err := defPuller.Pull(context.Background(), "", "freebsd", "amd64", nil); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on empty ref, got %v", err)
	}
	if _, err := defPuller.Pull(context.Background(), ":::invalid@@@", "freebsd", "amd64", nil); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on malformed ref, got %v", err)
	}

	// 5. Nonexistent image -> ErrImagePull
	if _, err := puller.Pull(context.Background(), host+"/k3freebsd/missing:v1", "freebsd", "amd64", []contracts.RegistryAuth{
		{Username: "u", Password: "p"},
	}); !contracts.HasCode(err, contracts.ErrImagePull) {
		t.Fatalf("expected ErrImagePull on 404 image, got %v", err)
	}
}
