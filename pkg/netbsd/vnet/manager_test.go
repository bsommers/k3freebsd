package vnet_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/netbsd/vnet"
)

func TestEnsureHostInterfacesCreatesBridgeAndK3lo0WithSysctls(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		// Simulate interfaces not existing yet when probed with `ifconfig <name>`
		if call.Name == "ifconfig" && len(call.Args) == 1 {
			return execseam.Result{ExitCode: 1}, errors.New("does not exist")
		}
		return execseam.Result{}, nil
	})

	mgr := vnet.NewManager(fake, "k3fbsd0", "k3lo0", netip.MustParsePrefix("10.42.0.1/24"))
	if err := mgr.EnsureHostInterfaces(context.Background()); err != nil {
		t.Fatalf("EnsureHostInterfaces failed: %v", err)
	}

	var cmds []string
	for _, c := range fake.Calls() {
		cmds = append(cmds, c.Name+" "+strings.Join(c.Args, " "))
	}
	joined := strings.Join(cmds, "\n")
	for _, expected := range []string{
		"kldload -n if_bridge",
		"kldload -n if_epair",
		"kldload -n pf",
		"sysctl net.inet.ip.forwarding=1",
		"sysctl net.link.bridge.pfil_member=1",
		"sysctl net.link.bridge.pfil_bridge=0",
		"sysctl net.pf.filter_local=1",
		"ifconfig bridge create name k3fbsd0",
		"ifconfig k3fbsd0 inet 10.42.0.1/24 up",
		"ifconfig lo create name k3lo0",
		"ifconfig k3lo0 up",
	} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("missing command %q in:\n%s", expected, joined)
		}
	}
}

func TestEnsureHostInterfacesFailsOnSysctlError(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.OnFunc("sysctl", []string{"net.pf.filter_local=1"}, func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{ExitCode: 1}, errors.New("unknown oid")
	})
	fake.SetFallback(func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{}, nil
	})

	mgr := vnet.NewManager(fake, "k3fbsd0", "k3lo0", netip.MustParsePrefix("10.42.0.1/24"))
	err := mgr.EnsureHostInterfaces(context.Background())
	if !contracts.HasCode(err, contracts.ErrNetworkSetup) {
		t.Fatalf("expected ErrNetworkSetup, got %v", err)
	}
}

func TestAttachPodConfiguresEpairBridgeAndJailedLoopback(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		if call.Name == "ifconfig" && len(call.Args) == 2 && call.Args[0] == "epair" && call.Args[1] == "create" {
			return execseam.Result{Stdout: "epair7a\n"}, nil
		}
		return execseam.Result{}, nil
	})

	mgr := vnet.NewManager(fake, "k3fbsd0", "k3lo0", netip.MustParsePrefix("10.42.0.1/24"))
	alloc, err := mgr.AttachPod(
		context.Background(),
		"uid-abcdef123456",
		"jail-1",
		netip.MustParseAddr("10.42.0.10"),
		netip.MustParseAddr("10.42.0.1"),
		24,
		1420,
	)
	if err != nil {
		t.Fatalf("AttachPod failed: %v", err)
	}
	if alloc.HostIfName != "veth_uidabcde" || alloc.JailIfName != "eth0" {
		t.Fatalf("unexpected ifnames: %+v", alloc)
	}

	var cmds []string
	for _, c := range fake.Calls() {
		cmds = append(cmds, c.Name+" "+strings.Join(c.Args, " "))
	}
	joined := strings.Join(cmds, "\n")
	for _, expected := range []string{
		"ifconfig epair7a name veth_uidabcde mtu 1420 up",
		"ifconfig k3fbsd0 addm veth_uidabcde up",
		"ifconfig epair7b vnet jail-1",
		"jexec jail-1 ifconfig epair7b name eth0",
		"jexec jail-1 ifconfig lo0 inet 127.0.0.1/8 up",
		"jexec jail-1 ifconfig eth0 inet 10.42.0.10/24 mtu 1420 up",
		"jexec jail-1 route -4 add -net 0.0.0.0/0 10.42.0.1",
	} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("missing command %q in:\n%s", expected, joined)
		}
	}
}

func TestAttachPodRollsBackHostEpairOnJexecFailure(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		if call.Name == "ifconfig" && len(call.Args) == 2 && call.Args[0] == "epair" {
			return execseam.Result{Stdout: "epair3a\n"}, nil
		}
		if call.Name == "jexec" {
			return execseam.Result{ExitCode: 1, Stderr: "jail gone"}, errors.New("jexec failed")
		}
		return execseam.Result{}, nil
	})

	mgr := vnet.NewManager(fake, "k3fbsd0", "k3lo0", netip.MustParsePrefix("10.42.0.1/24"))
	_, err := mgr.AttachPod(context.Background(), "uid-99998888", "jail-dead",
		netip.MustParseAddr("10.42.0.11"), netip.MustParseAddr("10.42.0.1"), 24, 1420)
	if err == nil {
		t.Fatal("expected error on jexec failure")
	}

	var sawDestroy bool
	for _, c := range fake.Calls() {
		if c.Name == "ifconfig" && len(c.Args) == 2 && c.Args[0] == "veth_uid99998" && c.Args[1] == "destroy" {
			sawDestroy = true
		}
	}
	if !sawDestroy {
		t.Fatal("expected rollback destroy of host epair interface")
	}
}

func TestSyncLoopbackVIPsAddIdempotentAndRemove(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, _ execseam.RecordedCall) (execseam.Result, error) {
		return execseam.Result{}, nil
	})

	mgr := vnet.NewManager(fake, "k3fbsd0", "k3lo0", netip.MustParsePrefix("10.42.0.1/24"))
	vip1 := netip.MustParseAddr("10.43.0.10")
	vip2 := netip.MustParseAddr("10.43.0.20")

	if err := mgr.SyncLoopbackVIPs(context.Background(), []netip.Addr{vip1, vip2}); err != nil {
		t.Fatal(err)
	}
	// Re-sync same set -> no extra ifconfig calls
	before := len(fake.Calls())
	if err := mgr.SyncLoopbackVIPs(context.Background(), []netip.Addr{vip1, vip2}); err != nil {
		t.Fatal(err)
	}
	if len(fake.Calls()) != before {
		t.Fatalf("expected idempotent VIP sync with 0 calls, got %d", len(fake.Calls())-before)
	}

	// Remove vip1
	if err := mgr.SyncLoopbackVIPs(context.Background(), []netip.Addr{vip2}); err != nil {
		t.Fatal(err)
	}
	last := fake.Calls()[len(fake.Calls())-1]
	if last.Name != "ifconfig" || strings.Join(last.Args, " ") != "k3lo0 inet 10.43.0.10 -alias" {
		t.Fatalf("expected -alias for vip1, got %v %v", last.Name, last.Args)
	}
}
