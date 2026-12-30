package contracts_test

import (
	"errors"
	"net/netip"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

func TestCodedErrorUnwrapAndIs(t *testing.T) {
	underlying := errors.New("dataset busy")
	err := contracts.NewError(contracts.ErrStorageSetup, "zfs destroy failed", underlying)
	if !contracts.HasCode(err, contracts.ErrStorageSetup) {
		t.Fatalf("expected code %s, got %v", contracts.ErrStorageSetup, err)
	}
	if !errors.Is(err, underlying) {
		t.Fatalf("expected errors.Is underlying")
	}
}

func TestPodSandboxSpecValidate(t *testing.T) {
	valid := contracts.PodSandboxSpec{
		PodUID:       "uid-1",
		Namespace:    "default",
		Name:         "web",
		RuntimeClass: contracts.RuntimeClassFreeBSD,
		Containers: []contracts.ContainerSpec{
			{Name: "app", Image: "ghcr.io/dfr/freebsd-runtime:15.1", Command: []string{"/bin/sh"}},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}

	invalid := valid
	invalid.PodUID = ""
	if err := invalid.Validate(); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec, got %v", err)
	}

	p := netip.MustParsePrefix("10.42.0.10/24")
	if p.Addr().String() != "10.42.0.10" {
		t.Fatal("unexpected addr parse")
	}
}
