package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bsommers/k3freebsd/pkg/certs"
	"github.com/bsommers/k3freebsd/pkg/config"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func TestCLIDoctorAndUsage(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI(context.Background(), nil, strings.NewReader(""), &out, &errBuf, execseam.NewFakeRunner()); code != 2 {
		t.Fatalf("expected exit 2 on missing subcommand, got %d", code)
	}
	if code := runCLI(context.Background(), []string{"unknown"}, strings.NewReader(""), &out, &errBuf, execseam.NewFakeRunner()); code != 2 {
		t.Fatalf("expected exit 2 on unknown subcommand, got %d", code)
	}

	fake := execseam.NewFakeRunner()
	fake.On("sysctl", []string{"-n", "kern.racct.enable"}, execseam.Result{Stdout: "1\n"})
	fake.On("ocijail", []string{"--version"}, execseam.Result{Stdout: "0.7.0\n"})
	fake.On("pfctl", []string{"-si"}, execseam.Result{Stdout: "Status: Enabled\n"})

	out.Reset()
	if code := runCLI(context.Background(), []string{"doctor"}, strings.NewReader(""), &out, &errBuf, fake); code != 0 {
		t.Fatalf("expected doctor exit 0, got %d (out=%s)", code, out.String())
	}
	if !strings.Contains(out.String(), "[PASS]") {
		t.Fatalf("unexpected doctor output: %s", out.String())
	}

	// Failing doctor
	out.Reset()
	if code := runCLI(context.Background(), []string{"doctor"}, strings.NewReader(""), &out, &errBuf, execseam.NewFakeRunner()); code != 1 {
		t.Fatalf("expected doctor exit 1 on failed probes, got %d", code)
	}
}

func TestCLIHookNetSetup(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := runCLI(context.Background(), []string{"hook"}, strings.NewReader(""), &out, &errBuf, nil); code != 1 {
		t.Fatalf("expected hook missing arg exit 1, got %d", code)
	}
	if code := runCLI(context.Background(), []string{"hook", "net-setup"}, strings.NewReader("not-json"), &out, &errBuf, nil); code != 1 {
		t.Fatalf("expected hook bad JSON exit 1, got %d", code)
	}
	if code := runCLI(context.Background(), []string{"hook", "net-setup"}, strings.NewReader(`{"ociVersion":"1.0.2"}`), &out, &errBuf, nil); code != 1 {
		t.Fatalf("expected hook missing id exit 1, got %d", code)
	}

	var gotTarget, gotJID string
	prevHook := DefaultNetSetupHook
	DefaultNetSetupHook = func(_ context.Context, targetID, jailID string, _ ociHookState) error {
		gotTarget = targetID
		gotJID = jailID
		return nil
	}
	defer func() { DefaultNetSetupHook = prevHook }()

	stateJSON := `{"ociVersion":"1.1.0","id":"pod-1-ctr","status":"created","pid":4242,"annotations":{"org.freebsd.jail.jid":"17","io.kubernetes.pod.uid":"uid-abc"}}`
	if code := runCLI(context.Background(), []string{"hook", "net-setup"}, strings.NewReader(stateJSON), &out, &errBuf, nil); code != 0 {
		t.Fatalf("expected hook net-setup exit 0, got %d (stderr=%s)", code, errBuf.String())
	}
	if gotTarget != "uid-abc" || gotJID != "17" {
		t.Fatalf("got target=%q jid=%q, want uid-abc / 17", gotTarget, gotJID)
	}
}

func TestCLIServerLifecycleStatusAndDualLock(t *testing.T) {
	dataDir := t.TempDir()
	runDir := t.TempDir()
	binDir := t.TempDir()

	// Offline status returns exit 1
	var out, errBuf bytes.Buffer
	if code := runCLI(context.Background(), []string{"status", "--run-dir", runDir}, strings.NewReader(""), &out, &errBuf, nil); code != 1 {
		t.Fatalf("expected status exit 1 when offline, got %d", code)
	}

	// Pre-bind listeners on ephemeral ports for kine & apiserver (plus KCM 10257 / scheduler 10259 if free, or pre-listen)
	kineLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer kineLn.Close()
	kinePort := kineLn.Addr().(*net.TCPAddr).Port

	apiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer apiLn.Close()
	apiPort := apiLn.Addr().(*net.TCPAddr).Port

	// If 10257 or 10259 are not already listening on host, open temporary local listeners so waitTCP succeeds instantaneously
	if l, err := net.Listen("tcp", "127.0.0.1:10257"); err == nil {
		defer l.Close()
	}
	if l, err := net.Listen("tcp", "127.0.0.1:10259"); err == nil {
		defer l.Close()
	}

	for _, name := range []string{"kine", "kube-apiserver", "kube-controller-manager", "kube-scheduler"} {
		script := "#!/bin/sh\ntrap 'exit 0' TERM INT\nwhile :; do sleep 0.05; done\n"
		if err := os.WriteFile(filepath.Join(binDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	startedNode := make(chan struct{})
	prevStarter := DefaultNodeStarter
	DefaultNodeStarter = func(_ context.Context, _ config.ServerConfig, _ *certs.BundlePaths) error {
		close(startedNode)
		return nil
	}
	defer func() { DefaultNodeStarter = prevStarter }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serverArgs := []string{
		"server",
		"--data-dir", dataDir,
		"--run-dir", runDir,
		"--payload-bin-dir", binDir,
		"--node-name", "test-node",
		"--apiserver-port", fmt.Sprintf("%d", apiPort),
		"--kine-port", fmt.Sprintf("%d", kinePort),
	}

	serverDone := make(chan int, 1)
	var srvOut, srvErr bytes.Buffer
	go func() {
		serverDone <- runCLI(ctx, serverArgs, strings.NewReader(""), &srvOut, &srvErr, nil)
	}()

	select {
	case <-startedNode:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for server startup; stderr=%s", srvErr.String())
	}

	// Wait briefly for server.status.json to be written
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(runDir, "server.status.json")); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Query `k3freebsd status` while running
	var stOut, stErr bytes.Buffer
	if code := runCLI(context.Background(), []string{"status", "--run-dir", runDir}, strings.NewReader(""), &stOut, &stErr, nil); code != 0 {
		t.Fatalf("expected status exit 0 while running, got %d (stderr=%s)", code, stErr.String())
	}
	if !strings.Contains(stOut.String(), "test-node") {
		t.Fatalf("unexpected status output: %s", stOut.String())
	}

	// Concurrent second `k3freebsd server` on same --data-dir must fail immediately due to workdir lock
	var dupOut, dupErr bytes.Buffer
	if code := runCLI(context.Background(), serverArgs, strings.NewReader(""), &dupOut, &dupErr, nil); code != 1 {
		t.Fatalf("expected second server on same data-dir to fail with exit 1, got %d", code)
	}

	cancel()
	select {
	case code := <-serverDone:
		if code != 0 {
			t.Fatalf("expected clean server shutdown exit 0, got %d (stderr=%s)", code, srvErr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server shutdown")
	}
}
