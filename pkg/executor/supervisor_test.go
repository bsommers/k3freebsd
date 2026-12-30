package executor_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/executor"
)

func TestBuildControlPlaneSpecsDisablesLinuxVolumeAndNodeIPAMControllers(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultServerConfig()
	cfg.DataDir = dir
	cfg.PayloadBinDir = dir
	cfg.APIServerPort = 16444
	cfg.KinePort = 12379
	pki, err := certs.EnsurePKIWithPort(dir, "node1", cfg.APIServerPort, nil, []string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}

	specs := executor.BuildControlPlaneSpecs(cfg, pki)
	if len(specs) != 4 {
		t.Fatalf("got %d specs, want 4 (kine, kube-apiserver, kube-controller-manager, kube-scheduler)", len(specs))
	}
	if specs[0].Name != "kine" || !strings.Contains(strings.Join(specs[0].Args, " "), "_journal=WAL") {
		t.Fatalf("unexpected kine spec: %+v", specs[0])
	}
	if specs[0].ReadyTCPAddr != "127.0.0.1:12379" || specs[1].ReadyTCPAddr != "127.0.0.1:16444" {
		t.Fatalf("custom ports not wired into ReadyTCPAddr: %+v / %+v", specs[0], specs[1])
	}
	kcmArgs := strings.Join(specs[2].Args, " ")
	if !strings.Contains(kcmArgs, "-persistentvolume-attach-detach-controller") || !strings.Contains(kcmArgs, "-node-ipam-controller") {
		t.Fatalf("KCM must disable attach-detach and node-ipam controllers: %s", kcmArgs)
	}
}

func TestSupervisorStartsInOrderAndStopsReverseOrder(t *testing.T) {
	dir := t.TempDir()
	orderLog := filepath.Join(dir, "order.txt")
	sup := executor.NewSupervisor(dir, []executor.ComponentSpec{
		{
			Name:   "first",
			Binary: "/bin/sh",
			Args:   []string{"-c", "echo start:first >> " + orderLog + "; trap 'echo stop:first >> " + orderLog + "; exit 0' TERM; while :; do sleep 0.05; done"},
		},
		{
			Name:   "second",
			Binary: "/bin/sh",
			Args:   []string{"-c", "echo start:second >> " + orderLog + "; trap 'echo stop:second >> " + orderLog + "; exit 0' TERM; while :; do sleep 0.05; done"},
		},
	})
	ctx := context.Background()
	if err := sup.Start(ctx); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	// Wait briefly for shell traps to be installed
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b, _ := os.ReadFile(orderLog)
		if strings.Contains(string(b), "start:first") && strings.Contains(string(b), "start:second") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := sup.Status()
	if !st["first"].Running || !st["second"].Running {
		t.Fatalf("expected both running: %+v", st)
	}
	stopCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := sup.Stop(stopCtx); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	st = sup.Status()
	if st["first"].Running || st["second"].Running {
		t.Fatalf("expected all stopped: %+v", st)
	}
	rawOrder, err := os.ReadFile(orderLog)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(rawOrder))
	want := "start:first\nstart:second\nstop:second\nstop:first"
	if got != want {
		t.Fatalf("ordered lifecycle mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestWorkDirLockPreventsConcurrentServer(t *testing.T) {
	if _, err := executor.AcquireWorkDirLock(""); !contracts.HasCode(err, contracts.ErrInvalidSpec) {
		t.Fatalf("expected ErrInvalidSpec on empty workDir, got %v", err)
	}
	dir := t.TempDir()
	l1, err := executor.AcquireWorkDirLock(dir)
	if err != nil {
		t.Fatalf("first lock failed: %v", err)
	}
	defer l1.Release()

	if _, err := executor.AcquireWorkDirLock(dir); !contracts.HasCode(err, contracts.ErrAlreadyExists) {
		t.Fatalf("expected ErrAlreadyExists on concurrent workdir lock, got %v", err)
	}

	if err := l1.Release(); err != nil {
		t.Fatalf("release failed: %v", err)
	}
	// Idempotent second release
	if err := l1.Release(); err != nil {
		t.Fatalf("idempotent release failed: %v", err)
	}

	l2, err := executor.AcquireWorkDirLock(dir)
	if err != nil {
		t.Fatalf("re-acquire after release failed: %v", err)
	}
	_ = l2.Release()
}

func TestSupervisorRollbackOnMissingBinaryAndStartupCrash(t *testing.T) {
	// Case 1: first component starts, second binary is missing -> first is rolled back and ErrPrerequisite returned
	dir := t.TempDir()
	supMissing := executor.NewSupervisor(dir, []executor.ComponentSpec{
		{Name: "kine", Binary: "/bin/sh", Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 0.05; done"}},
		{Name: "kube-apiserver", Binary: filepath.Join(dir, "nonexistent-kube-apiserver")},
	})
	err := supMissing.Start(context.Background())
	if !contracts.HasCode(err, contracts.ErrPrerequisite) {
		t.Fatalf("expected ErrPrerequisite for missing binary, got %v", err)
	}
	if supMissing.Status()["kine"].Running {
		t.Fatal("expected kine rolled back after missing kube-apiserver binary")
	}

	// Case 2: second component exits prematurely while waiting for ReadyTCPAddr -> first rolled back, ErrSandboxSpawn
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unusedAddr := ln.Addr().String()
	_ = ln.Close()

	supPremature := executor.NewSupervisor(
		t.TempDir(),
		[]executor.ComponentSpec{
			{Name: "kine", Binary: "/bin/sh", Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 0.05; done"}},
			{Name: "kube-apiserver", Binary: "/bin/sh", Args: []string{"-c", "exit 1"}, ReadyTCPAddr: unusedAddr},
		},
		executor.WithReadyTimeout(500*time.Millisecond),
	)
	err = supPremature.Start(context.Background())
	if !contracts.HasCode(err, contracts.ErrSandboxSpawn) {
		t.Fatalf("expected ErrSandboxSpawn on premature exit, got %v", err)
	}
	if supPremature.Status()["kine"].Running {
		t.Fatal("expected kine rolled back after premature apiserver exit")
	}
}

func TestSupervisorKineCrashTriggersSupervisedShutdownAndRestart(t *testing.T) {
	// 1. Default policy: kine crash triggers supervised shutdown of dependent processes
	dir1 := t.TempDir()
	supShutdown := executor.NewSupervisor(
		dir1,
		[]executor.ComponentSpec{
			{Name: "kine", Binary: "/bin/sh", Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 0.05; done"}},
			{Name: "kube-apiserver", Binary: "/bin/sh", Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 0.05; done"}},
		},
		executor.WithStopTimeout(1*time.Second),
	)
	if err := supShutdown.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	kinePID := supShutdown.Status()["kine"].PID
	_ = syscall.Kill(-kinePID, syscall.SIGKILL)

	select {
	case <-supShutdown.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for supervised crash shutdown")
	}
	if !contracts.HasCode(supShutdown.FatalErr(), contracts.ErrSandboxSpawn) {
		t.Fatalf("expected ErrSandboxSpawn fatal error, got %v", supShutdown.FatalErr())
	}
	if supShutdown.Status()["kube-apiserver"].Running {
		t.Fatal("dependent kube-apiserver should have been shut down when kine crashed")
	}

	// 2. Restart policy: transient crash automatically restarts component
	dir2 := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	supRestart := executor.NewSupervisor(
		dir2,
		[]executor.ComponentSpec{
			{Name: "kine", Binary: "/bin/sh", Args: []string{"-c", "trap 'exit 0' TERM; while :; do sleep 0.05; done"}},
		},
		executor.WithRestartPolicy(1, 20*time.Millisecond),
		executor.WithStopTimeout(1*time.Second),
	)
	if err := supRestart.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer supRestart.Stop(context.Background())

	origPID := supRestart.Status()["kine"].PID
	_ = syscall.Kill(-origPID, syscall.SIGKILL)

	deadline := time.Now().Add(2 * time.Second)
	restarted := false
	for time.Now().Before(deadline) {
		st := supRestart.Status()["kine"]
		if st.Running && st.Restarts == 1 && st.PID != origPID {
			restarted = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !restarted {
		t.Fatalf("expected kine to auto-restart once, status=%+v", supRestart.Status()["kine"])
	}
}

func TestBuildMetricsServerSpecDetectsNativeBinary(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultServerConfig()
	cfg.DataDir = dir
	cfg.PayloadBinDir = dir
	pki, err := certs.EnsurePKIWithPort(dir, "node1", cfg.APIServerPort, nil, []string{"localhost"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := executor.BuildMetricsServerSpec(cfg, pki); ok {
		t.Fatal("expected BuildMetricsServerSpec=false when binary absent")
	}
	if err := os.WriteFile(filepath.Join(dir, "metrics-server"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	spec, ok := executor.BuildMetricsServerSpec(cfg, pki)
	if !ok || spec.Name != "metrics-server" || spec.ReadyTCPAddr != "127.0.0.1:10251" {
		t.Fatalf("unexpected BuildMetricsServerSpec: ok=%v spec=%+v", ok, spec)
	}
}
