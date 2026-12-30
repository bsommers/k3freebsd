package rctl_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/rctl"
)

func TestCheckEnabledVerifiesRacctSysctl(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.On("sysctl", []string{"-n", "kern.racct.enable"}, execseam.Result{Stdout: "1\n"})
	mgr := rctl.NewManager(fake)
	if err := mgr.CheckEnabled(context.Background()); err != nil {
		t.Fatalf("expected CheckEnabled pass, got %v", err)
	}

	fakeOff := execseam.NewFakeRunner()
	fakeOff.On("sysctl", []string{"-n", "kern.racct.enable"}, execseam.Result{Stdout: "0\n"})
	if err := rctl.NewManager(fakeOff).CheckEnabled(context.Background()); !contracts.HasCode(err, contracts.ErrPrerequisite) {
		t.Fatalf("expected ErrPrerequisite when racct=0, got %v", err)
	}
}

func TestApplyLimitsMapsMilliCPUToPcpuFloorMemoryAndRollsBackOnError(t *testing.T) {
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
			t.Fatalf("call[%d] = %v, want %q", i, got, w)
		}
	}

	// Invalid jail name
	if err := mgr.ApplyLimits(context.Background(), "bad:name", contracts.ResourceLimits{MilliCPU: 100}); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on invalid jail name, got %v", err)
	}

	// Rollback test: memoryuse fails after pcpu succeeds -> RemoveLimits ("rctl -r jail:ctr-2:") runs
	failFake := execseam.NewFakeRunner()
	failFake.On("rctl", []string{"-a", "jail:ctr-2:pcpu:deny=150"}, execseam.Result{})
	failFake.OnFunc("rctl", []string{"-a", "jail:ctr-2:memoryuse:deny=1024"}, func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{ExitCode: 1}, errors.New("rctl error")
	})
	failFake.On("rctl", []string{"-r", "jail:ctr-2:"}, execseam.Result{})
	if err := rctl.NewManager(failFake).ApplyLimits(context.Background(), "ctr-2", contracts.ResourceLimits{
		MilliCPU:    1500,
		MemoryBytes: 1024,
	}); !contracts.HasCode(err, contracts.ErrSandboxSpawn) {
		t.Fatalf("expected ErrSandboxSpawn, got %v", err)
	}
	calls := failFake.Calls()
	if len(calls) != 3 || calls[2].Args[0] != "-r" {
		t.Fatalf("expected rollback rctl -r call, got %+v", calls)
	}
}

func TestReadUsageParsesRctlRawKeyValues(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.On("rctl", []string{"-u", "jail:ctr-1:"}, execseam.Result{
		Stdout: "cputime=14\nmemoryuse=536870912\nvmemoryuse=1073741824\npcpu=25\nopenfiles=12\nmalformed\nbadnum=abc\n",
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
	if st.WorkingSetBytes != 536870912 || st.RSSBytes != 536870912 {
		t.Fatalf("got WorkingSetBytes=%d RSSBytes=%d, want 536870912", st.WorkingSetBytes, st.RSSBytes)
	}

	if _, err := mgr.ReadUsage(context.Background(), ""); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on empty jailName, got %v", err)
	}
}
