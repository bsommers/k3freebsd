package addons_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/addons"
	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func TestRenderBootstrapManifestsIncludesRuntimeStorageDNSAndMetrics(t *testing.T) {
	yaml := addons.RenderBootstrapManifests("10.43.0.10", "ghcr.io/bsommers/k3freebsd-metrics-server:v0.7.2")
	for _, needle := range []string{
		"kind: RuntimeClass",
		"handler: freebsd",
		"handler: linux",
		"handler: vm",
		"kind: StorageClass",
		"provisioner: k3freebsd.io/zfs-local",
		"clusterIP: 10.43.0.10",
		"kind: ClusterRoleBinding",
		"v1beta1.metrics.k8s.io",
	} {
		if !strings.Contains(yaml, needle) {
			t.Fatalf("manifest bundle missing %q", needle)
		}
	}
}

func TestReconcilerApplyIsIdempotentAndRollsBackOnFailure(t *testing.T) {
	dir := t.TempDir()
	fake := execseam.NewFakeRunner()
	manifestPath := filepath.Join(dir, "00-bootstrap.yaml")

	rec := addons.NewReconciler(dir, fake, "kubectl", "/etc/k3freebsd.yaml")

	// Invalid inputs rejected
	if _, err := rec.Apply(context.Background(), "bad-ip", "img:1"); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on bad IP, got %v", err)
	}
	if _, err := rec.Apply(context.Background(), "10.43.0.10", "  "); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on empty image, got %v", err)
	}

	// Simulate transient kubectl failure -> must not cache digest, retry must re-run kubectl
	attempts := 0
	fake.OnFunc("kubectl", []string{"--kubeconfig=/etc/k3freebsd.yaml", "apply", "-f", manifestPath}, func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		attempts++
		if attempts == 1 {
			return execseam.Result{ExitCode: 1, Stderr: "apiserver not ready"}, contracts.NewError(contracts.ErrInternal, "exit 1", nil)
		}
		return execseam.Result{Stdout: "applied\n"}, nil
	})

	if applied, err := rec.Apply(context.Background(), "10.43.0.10", "metrics:v1"); err == nil || applied {
		t.Fatalf("expected first apply failure, got applied=%v err=%v", applied, err)
	}

	// Retry succeeds
	applied, err := rec.Apply(context.Background(), "10.43.0.10", "metrics:v1")
	if err != nil || !applied {
		t.Fatalf("expected retry to apply cleanly, got applied=%v err=%v", applied, err)
	}

	// Repeated apply with identical inputs is a strict no-op (zero additional kubectl calls)
	applied, err = rec.Apply(context.Background(), "10.43.0.10", "metrics:v1")
	if err != nil || applied {
		t.Fatalf("expected repeated apply to be no-op, got applied=%v err=%v", applied, err)
	}
	if len(fake.Calls()) != 2 {
		t.Fatalf("expected 2 total kubectl calls (1 failed + 1 succeeded, 0 on idempotent repeat), got %d", len(fake.Calls()))
	}

	// Changing image triggers apply even across a new Reconciler instance reading the persisted hash
	rec2 := addons.NewReconciler(dir, fake, "kubectl", "/etc/k3freebsd.yaml")
	if applied, err := rec2.Apply(context.Background(), "10.43.0.10", "metrics:v1"); err != nil || applied {
		t.Fatalf("expected new reconciler instance to detect persisted hash no-op, got applied=%v err=%v", applied, err)
	}
	if applied, err := rec2.Apply(context.Background(), "10.43.0.10", "metrics:v2"); err != nil || !applied {
		t.Fatalf("expected updated image to trigger re-apply, got applied=%v err=%v", applied, err)
	}
}

func TestRenderBootstrapManifestsWithEndpointNative(t *testing.T) {
	yaml := addons.RenderBootstrapManifestsWithEndpoint("10.43.0.10", "native", "10.0.2.15")
	if strings.Contains(yaml, "kind: Deployment") {
		t.Fatalf("native mode must not emit Deployment:\n%s", yaml)
	}
	for _, needle := range []string{
		"kind: Endpoints",
		"kind: EndpointSlice",
		"10.0.2.15",
		"port: 10251",
		"v1beta1.metrics.k8s.io",
	} {
		if !strings.Contains(yaml, needle) {
			t.Fatalf("missing %q in native manifests:\n%s", needle, yaml)
		}
	}
}
