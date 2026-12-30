package doctor_test

import (
	"context"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/doctor"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func TestRunChecksFlagsDisabledRacct(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.On("sysctl", []string{"-n", "kern.racct.enable"}, execseam.Result{Stdout: "0\n"})
	fake.On("ocijail", []string{"--version"}, execseam.Result{Stdout: "ocijail version 0.7.0-dev\n"})
	fake.On("pfctl", []string{"-si"}, execseam.Result{Stdout: "Status: Enabled\n"})

	results := doctor.RunChecks(context.Background(), fake)
	var foundRacctFail bool
	for _, r := range results {
		if r.Name == "kern.racct.enable" && !r.Passed {
			foundRacctFail = true
		}
	}
	if !foundRacctFail {
		t.Fatalf("expected kern.racct.enable failure in %+v", results)
	}
	if doctor.AllPassed(results) {
		t.Fatal("expected AllPassed=false when racct is disabled")
	}
}

func TestRunChecksAllGreenAndMissingBinaries(t *testing.T) {
	fakeGreen := execseam.NewFakeRunner()
	fakeGreen.On("sysctl", []string{"-n", "kern.racct.enable"}, execseam.Result{Stdout: "1\n"})
	fakeGreen.On("ocijail", []string{"--version"}, execseam.Result{Stdout: "ocijail version 0.7.0\n"})
	fakeGreen.On("pfctl", []string{"-si"}, execseam.Result{Stdout: "Status: Enabled for 1 days\n"})

	green := doctor.RunChecks(context.Background(), fakeGreen)
	if !doctor.AllPassed(green) {
		t.Fatalf("expected all checks green, got %+v", green)
	}
	if doctor.AllPassed(nil) {
		t.Fatal("expected AllPassed(nil)=false")
	}

	// Empty FakeRunner simulates missing binaries / non-FreeBSD host -> all fail with actionable remediation
	fakeMissing := execseam.NewFakeRunner()
	red := doctor.RunChecks(context.Background(), fakeMissing)
	if len(red) != 3 {
		t.Fatalf("expected 3 check results, got %d", len(red))
	}
	for _, r := range red {
		if r.Passed || r.Remediation == "" {
			t.Fatalf("expected failed check with remediation, got %+v", r)
		}
	}
}
