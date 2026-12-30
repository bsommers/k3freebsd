package execseam_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func TestFakeRunnerRecordsAndDispatches(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.On("sysctl", []string{"-n", "kern.racct.enable"}, execseam.Result{Stdout: "1\n"})

	res, err := fake.Run(context.Background(), execseam.Spec{
		Name:  "sysctl",
		Args:  []string{"-n", "kern.racct.enable"},
		Stdin: bytes.NewBufferString(""),
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Stdout != "1\n" {
		t.Fatalf("got stdout %q, want %q", res.Stdout, "1\n")
	}
	if len(fake.Calls()) != 1 || fake.Calls()[0].Name != "sysctl" {
		t.Fatalf("unexpected recorded calls: %+v", fake.Calls())
	}
}

func TestFakeRunnerUnexpectedCommandFailsDeterministically(t *testing.T) {
	fake := execseam.NewFakeRunner()
	_, err := fake.Run(context.Background(), execseam.Spec{Name: "pfctl", Args: []string{"-sr"}})
	if !errors.Is(err, execseam.ErrUnexpectedCommand) {
		t.Fatalf("got err %v, want ErrUnexpectedCommand", err)
	}
}
