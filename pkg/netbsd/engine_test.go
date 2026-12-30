package netbsd_test

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/netbsd"
)

func TestEngineLifecycleAndServiceReconcile(t *testing.T) {
	tmp := t.TempDir()
	pfPath := filepath.Join(tmp, "pf.conf")
	if err := os.WriteFile(pfPath, []byte("set skip on lo0\nblock in all\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		if call.Name == "ifconfig" && len(call.Args) == 2 && call.Args[0] == "epair" {
			return execseam.Result{Stdout: "epair0a\n"}, nil
		}
		return execseam.Result{}, nil
	})

	eng, err := netbsd.NewEngine(netbsd.Config{
		ExtInterface:   "vtnet0",
		BridgeName:     "k3fbsd0",
		LoopbackClone:  "k3lo0",
		NodeIP:         netip.MustParseAddr("192.168.122.50"),
		NodePodCIDR:    netip.MustParsePrefix("10.42.0.0/24"),
		ClusterPodCIDR: netip.MustParsePrefix("10.42.0.0/16"),
		ServiceCIDR:    netip.MustParsePrefix("10.43.0.0/16"),
		StateDir:       filepath.Join(tmp, "net"),
		PfConfPath:     pfPath,
		MTU:            1420,
	}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Preflight(context.Background()); err != nil {
		t.Fatalf("Preflight failed: %v", err)
	}

	// Verify pf.conf kept user rules and added anchor blocks
	pfRaw, err := os.ReadFile(pfPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pfRaw), "set skip on lo0") || !strings.Contains(string(pfRaw), `rdr-anchor "k3freebsd/*"`) {
		t.Fatalf("pf.conf missing expected content:\n%s", string(pfRaw))
	}

	alloc, err := eng.SetupPodNetwork(context.Background(), "pod-x", "jail-x")
	if err != nil || alloc.PodIP.String() != "10.42.0.2" {
		t.Fatalf("SetupPodNetwork got %+v err=%v", alloc, err)
	}

	err = eng.ReconcileServices(context.Background(), []contracts.ServicePortRule{{
		Name:       "kube-system/metrics-server:https",
		Protocol:   "tcp",
		ClusterIP:  netip.MustParseAddr("10.43.0.50"),
		Port:       443,
		TargetPort: 10251,
		Endpoints:  []netip.Addr{alloc.PodIP},
	}})
	if err != nil {
		t.Fatalf("ReconcileServices failed: %v", err)
	}

	var sawLoAlias, sawPfValidate, sawPfLoad bool
	for _, c := range fake.Calls() {
		cmd := c.Name + " " + strings.Join(c.Args, " ")
		if cmd == "ifconfig k3lo0 inet 10.43.0.50/32 alias" {
			sawLoAlias = true
		}
		if cmd == "pfctl -nf -" {
			sawPfValidate = true
		}
		if cmd == "pfctl -a k3freebsd/services -f -" {
			sawPfLoad = true
		}
	}
	if !sawLoAlias || !sawPfValidate || !sawPfLoad {
		t.Fatalf("missing expected pf/k3lo0 calls (alias=%v validate=%v load=%v)", sawLoAlias, sawPfValidate, sawPfLoad)
	}

	// Empty rules flushes k3freebsd/services anchor and removes VIP alias
	if err := eng.ReconcileServices(context.Background(), nil); err != nil {
		t.Fatalf("ReconcileServices empty failed: %v", err)
	}
	var sawFlush, sawUnalias bool
	for _, c := range fake.Calls() {
		cmd := c.Name + " " + strings.Join(c.Args, " ")
		if cmd == "pfctl -a k3freebsd/services -F all" {
			sawFlush = true
		}
		if cmd == "ifconfig k3lo0 inet 10.43.0.50 -alias" {
			sawUnalias = true
		}
	}
	if !sawFlush || !sawUnalias {
		t.Fatalf("expected flush=%v unalias=%v", sawFlush, sawUnalias)
	}

	// Teardown destroys host veth and releases IPAM lease so next pod gets 10.42.0.2 again
	if err := eng.TeardownPodNetwork(context.Background(), "pod-x"); err != nil {
		t.Fatalf("TeardownPodNetwork failed: %v", err)
	}
	alloc2, err := eng.SetupPodNetwork(context.Background(), "pod-y", "jail-y")
	if err != nil || alloc2.PodIP.String() != "10.42.0.2" {
		t.Fatalf("expected reclaimed IP 10.42.0.2 after teardown, got %+v err=%v", alloc2, err)
	}
}

func TestEngineRejectsInvalidPfSyntaxWithoutLiveLoadAndReleasesIPAMOnVnetFailure(t *testing.T) {
	tmp := t.TempDir()
	fake := execseam.NewFakeRunner()
	fake.OnFunc("pfctl", []string{"-nf", "-"}, func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{ExitCode: 1, Stderr: "syntax error"}, errors.New("syntax error")
	})
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		if call.Name == "jexec" {
			return execseam.Result{ExitCode: 1}, errors.New("jexec failed")
		}
		if call.Name == "ifconfig" && len(call.Args) == 2 && call.Args[0] == "epair" {
			return execseam.Result{Stdout: "epair1a\n"}, nil
		}
		return execseam.Result{}, nil
	})

	eng, err := netbsd.NewEngine(netbsd.Config{
		NodeIP:         netip.MustParseAddr("192.168.122.50"),
		NodePodCIDR:    netip.MustParsePrefix("10.42.0.0/24"),
		ClusterPodCIDR: netip.MustParsePrefix("10.42.0.0/16"),
		ServiceCIDR:    netip.MustParsePrefix("10.43.0.0/16"),
		StateDir:       filepath.Join(tmp, "net"),
		PfConfPath:     filepath.Join(tmp, "pf.conf"),
	}, fake)
	if err != nil {
		t.Fatal(err)
	}

	// pfctl -nf - failure must abort before pfctl -a ... -f -
	err = eng.ReconcileServices(context.Background(), []contracts.ServicePortRule{{
		Name:       "default/svc:http",
		Protocol:   "tcp",
		ClusterIP:  netip.MustParseAddr("10.43.0.51"),
		Port:       80,
		TargetPort: 8080,
		Endpoints:  []netip.Addr{netip.MustParseAddr("10.42.0.5")},
	}})
	if !contracts.HasCode(err, contracts.ErrNetworkSetup) {
		t.Fatalf("expected ErrNetworkSetup on pfctl -nf - failure, got %v", err)
	}
	for _, c := range fake.Calls() {
		if c.Name == "pfctl" && len(c.Args) >= 3 && c.Args[2] == "-f" {
			t.Fatalf("live pfctl load executed despite -nf - failure: %v", c.Args)
		}
	}

	// SetupPodNetwork failure must release IPAM lease
	if _, err := eng.SetupPodNetwork(context.Background(), "pod-fail", "jail-fail"); !contracts.HasCode(err, contracts.ErrNetworkSetup) {
		t.Fatalf("expected ErrNetworkSetup on AttachPod failure, got %v", err)
	}
	// Verify pod-fail didn't permanently consume 10.42.0.2
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		if call.Name == "ifconfig" && len(call.Args) == 2 && call.Args[0] == "epair" {
			return execseam.Result{Stdout: "epair2a\n"}, nil
		}
		return execseam.Result{}, nil
	})
	alloc, err := eng.SetupPodNetwork(context.Background(), "pod-ok", "jail-ok")
	if err != nil || alloc.PodIP.String() != "10.42.0.2" {
		t.Fatalf("expected 10.42.0.2 after rollback release, got %+v err=%v", alloc, err)
	}
}
