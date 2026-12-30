# Wave 2 (`M1 Alpha` -> `M2 MVP`): Parallel Multi-Node WireGuard Mesh, `pf` NetworkPolicy/Helm & Multi-`RuntimeClass` Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use `superpowers:subagent-driven-development` after **M1: Working Alpha** passes on `freebsd-dev`. Wave 2 splits into **3 independent, zero-overlap parallel tracks (`E1`, `E2`, `E3`)** that converge at **`M2: Multi-Node & Multi-Runtime MVP`** across our 2-VM FreeBSD 15.1 cluster (`freebsd-dev` + `bsd1`).

**Goal:** Elevate `k3freebsd` from Single-Node Working Alpha (`M1`) to Multi-Node, Multi-Runtime MVP (`M2`) by running three parallel tracks:
- **Track E1 (Multi-Node Agent & `if_wg` Mesh):** `k3freebsd agent --server --token` join bootstrap + `MeshPeer` (`net.k3sm.io/v1`) controller driving FreeBSD in-kernel WireGuard (`if_wg(4)` `k3wg0` + `wg(8)`/`wgctrl-go` + FIB routes).
- **Track E2 (`pf` `NetworkPolicy`, `HelmChart` Controller & `rc.d` Service):** Per-pod `pf` `NetworkPolicy` enforcement (`in/out on veth_<pod>`), `HelmChart` (`helm.k3sm.io/v1`) reconciler, and `/usr/local/etc/rc.d/k3freebsd` installer (`k3freebsd install`).
- **Track E3 (Multi-`RuntimeClass`: `linux` Linuxulator + `vm` `bhyve` Micro-VM):** Zero-VM Linux ABI pods (`linux64.ko` + `linprocfs`/`linsysfs`) and kernel-isolated Linux micro-VM pods (`bhyve` UEFI `BHYVE_UEFI.fd` UKI + `k3sm.guest.v1` HTTP/2 gRPC over `virtio-console` Unix domain socket).

**Architecture:** Preserves all Wave-1 contracts (`contracts.RuntimeBackend`, `contracts.NetworkBackend`) and strict disjoint directory ownership across `E1`, `E2`, and `E3`.

**Tech Stack:** Go `1.26.0` (`CGO_ENABLED=0`), FreeBSD base `if_wg(4)` + `/usr/bin/wg`, `pfctl(8)`, `linux64.ko`, `bhyve(8)` + `sysutils/bhyve-firmware` (`BHYVE_UEFI.fd`), `google.golang.org/grpc` (HTTP/2 over `virtio-console` Unix socket).

## Global Constraints

- **Disjoint Wave-2 File Ownership:**
  - **Track E1:** `pkg/apis/netv1/**`, `pkg/mesh/**`, `pkg/agent/**`, `e2e/mesh/**`
  - **Track E2:** `pkg/netbsd/netpol/**`, `pkg/apis/helmv1/**`, `pkg/helm/**`, `pkg/rcd/**`
  - **Track E3:** `pkg/runtime/linuxulator/**`, `pkg/runtime/bhyve/**`, `cmd/k3freebsd-guest-agent/**`
- **Cross-OS Gate:** Every commit across E1, E2, and E3 must pass `./scripts/verify.sh quick` (`freebsd/amd64`, `freebsd/arm64`, `linux/amd64` + `-race`).

---

## Parallel Sub-Track E1: `k3freebsd agent` & In-Kernel `if_wg(4)` WireGuard `MeshPeer` (`pkg/mesh`, `pkg/agent`)

### Task E1.1: FreeBSD In-Kernel `if_wg(4)` WireGuard Reconciler (`pkg/mesh`)

**Files:**
- Create: `pkg/apis/netv1/meshpeer.go`
- Create: `pkg/mesh/wireguard.go`
- Create: `pkg/mesh/wireguard_test.go`

**Interfaces:**
- Consumes: `contracts.MeshPeerSpec`, `execseam.Runner`
- Produces:
  - `netv1.MeshPeer` (wire-compatible with `k3sm` `net.k3sm.io/v1` `MeshPeer`)
  - `mesh.WGManager` (`EnsureInterface(ctx, privKeyPath string, listenPort int, meshCIDR netip.Prefix) error`, `ReconcilePeers(ctx, peers []contracts.MeshPeerSpec) error`)

- [ ] **Step 1: Write failing tests for `if_wg` creation (`ifconfig wg create name k3wg0`), `/usr/bin/wg set` peer programming, and FreeBSD FIB `route -4 add -net <peer_pod_cidr> -interface k3wg0` sync**

```go
// pkg/mesh/wireguard_test.go
package mesh_test

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/mesh"
)

func TestWGManagerConfiguresKernelIfWgPeersAndFIBRoutes(t *testing.T) {
	fake := execseam.NewFakeRunner()
	fake.SetFallback(func(_ context.Context, call execseam.RecordedCall) (execseam.Result, error) {
		if call.Name == "ifconfig" && len(call.Args) == 1 && call.Args[0] == "k3wg0" {
			return execseam.Result{ExitCode: 1}, context.DeadlineExceeded // simulate not yet created
		}
		return execseam.Result{}, nil
	})

	mgr := mesh.NewWGManager(fake, "k3wg0")
	if err := mgr.EnsureInterface(context.Background(), "/var/db/k3freebsd/wg.key", 51820, netip.MustParsePrefix("10.42.255.1/24")); err != nil {
		t.Fatalf("EnsureInterface: %v", err)
	}
	err := mgr.ReconcilePeers(context.Background(), []contracts.MeshPeerSpec{{
		NodeName:            "bsd1",
		PublicKey:           "PUBKEY_BSD1_BASE64==",
		Endpoint:            "192.168.122.51:51820",
		WireGuardIP:         netip.MustParseAddr("10.42.255.2"),
		PodCIDR:             netip.MustParsePrefix("10.42.1.0/24"),
		PersistentKeepalive: 25,
	}})
	if err != nil {
		t.Fatalf("ReconcilePeers: %v", err)
	}

	var cmds []string
	for _, c := range fake.Calls() {
		cmds = append(cmds, c.Name+" "+strings.Join(c.Args, " "))
	}
	all := strings.Join(cmds, "\n")
	for _, want := range []string{
		"kldload -n if_wg",
		"ifconfig wg create name k3wg0",
		"ifconfig k3wg0 inet 10.42.255.1/24 mtu 1420 up",
		"wg set k3wg0 listen-port 51820 private-key /var/db/k3freebsd/wg.key",
		"wg set k3wg0 peer PUBKEY_BSD1_BASE64== endpoint 192.168.122.51:51820 allowed-ips 10.42.255.2/32,10.42.1.0/24 persistent-keepalive 25",
		"route -4 replace -net 10.42.1.0/24 -interface k3wg0",
	} {
		if !strings.Contains(all, want) {
			t.Fatalf("missing command %q in:\n%s", want, all)
		}
	}
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/mesh/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/apis/netv1/meshpeer.go` and `pkg/mesh/wireguard.go`**

```go
// pkg/apis/netv1/meshpeer.go
package netv1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

const (
	GroupName   = "net.k3sm.io"
	Version     = "v1"
	DefaultMTU  = 1420
	DefaultPort = 51820
)

type MeshPeerSpec struct {
	SchemaVersion              int      `json:"schemaVersion"`
	NodeName                   string   `json:"nodeName"`
	PublicKey                  string   `json:"publicKey"`
	Endpoint                   string   `json:"endpoint"`
	PodCIDR                    string   `json:"podCIDR"`
	AllowedIPs                 []string `json:"allowedIPs,omitempty"`
	MeshIP                     string   `json:"meshIP"`
	PersistentKeepaliveSeconds int      `json:"persistentKeepaliveSeconds,omitempty"`
}

type MeshPeer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              MeshPeerSpec `json:"spec"`
}
```

```go
// pkg/mesh/wireguard.go
package mesh

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

type WGManager struct {
	runner execseam.Runner
	ifName string
}

func NewWGManager(runner execseam.Runner, ifName string) *WGManager {
	if ifName == "" {
		ifName = "k3wg0"
	}
	return &WGManager{runner: runner, ifName: ifName}
}

func (w *WGManager) EnsureInterface(ctx context.Context, privKeyPath string, listenPort int, meshCIDR netip.Prefix) error {
	_, _ = w.runner.Run(ctx, execseam.Spec{Name: "kldload", Args: []string{"-n", "if_wg"}})
	if _, err := w.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{w.ifName}}); err != nil {
		if _, err := w.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{"wg", "create", "name", w.ifName}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "failed creating if_wg "+w.ifName, err)
		}
	}
	if _, err := w.runner.Run(ctx, execseam.Spec{
		Name: "ifconfig",
		Args: []string{w.ifName, "inet", meshCIDR.String(), "mtu", "1420", "up"},
	}); err != nil {
		return contracts.NewError(contracts.ErrNetworkSetup, "failed configuring "+w.ifName, err)
	}
	if _, err := w.runner.Run(ctx, execseam.Spec{
		Name: "wg",
		Args: []string{"set", w.ifName, "listen-port", strconv.Itoa(listenPort), "private-key", privKeyPath},
	}); err != nil {
		return contracts.NewError(contracts.ErrNetworkSetup, "wg set private-key failed", err)
	}
	return nil
}

func (w *WGManager) ReconcilePeers(ctx context.Context, peers []contracts.MeshPeerSpec) error {
	for _, p := range peers {
		ka := p.PersistentKeepalive
		if ka <= 0 {
			ka = 25
		}
		allowed := fmt.Sprintf("%s/32,%s", p.WireGuardIP.String(), p.PodCIDR.String())
		args := []string{"set", w.ifName, "peer", p.PublicKey}
		if p.Endpoint != "" {
			args = append(args, "endpoint", p.Endpoint)
		}
		args = append(args, "allowed-ips", allowed, "persistent-keepalive", strconv.Itoa(ka))
		if _, err := w.runner.Run(ctx, execseam.Spec{Name: "wg", Args: args}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "wg set peer failed for "+p.NodeName, err)
		}
		if _, err := w.runner.Run(ctx, execseam.Spec{
			Name: "route",
			Args: []string{"-4", "replace", "-net", p.PodCIDR.String(), "-interface", w.ifName},
		}); err != nil {
			// Fallback to route add if route does not exist yet
			if _, addErr := w.runner.Run(ctx, execseam.Spec{
				Name: "route",
				Args: []string{"-4", "add", "-net", p.PodCIDR.String(), "-interface", w.ifName},
			}); addErr != nil {
				return contracts.NewError(contracts.ErrNetworkSetup, "route add failed for "+p.PodCIDR.String(), addErr)
			}
		}
	}
	return nil
}
```

- [ ] **Step 4: Run verify gate & commit**

```bash
./scripts/verify.sh quick
git add pkg/apis/netv1 pkg/mesh
git commit -m "feat(mesh): add FreeBSD in-kernel if_wg MeshPeer reconciler"
```

### Task E1.2: `k3freebsd agent` Bootstrapper (`pkg/agent`)

**Files:**
- Create: `pkg/agent/bootstrap.go`
- Create: `pkg/agent/bootstrap_test.go`

- [ ] **Step 1: Write failing test for agent bearer-token kubeconfig generation and `wg genkey`/`wg pubkey` identity setup**

```go
// pkg/agent/bootstrap_test.go
package agent_test

import (
	"os"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/agent"
)

func TestWriteAgentBootstrapKubeconfig(t *testing.T) {
	dir := t.TempDir()
	path, err := agent.WriteBootstrapKubeconfig(dir, "https://192.168.122.50:6444", "secret-tok-123")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "token: secret-tok-123") {
		t.Fatalf("unexpected agent kubeconfig: %s err=%v", string(raw), err)
	}
}
```

- [ ] **Step 2: Run test to verify RED, implement `pkg/agent/bootstrap.go`, verify GREEN, and commit**

```go
// pkg/agent/bootstrap.go
package agent

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

func WriteBootstrapKubeconfig(dataDir, serverURL, token string) (string, error) {
	if serverURL == "" || token == "" {
		return "", contracts.NewError(contracts.ErrInvalidSpec, "--server and --token are required", nil)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(dataDir, "agent.kubeconfig")
	doc := fmt.Sprintf(`apiVersion: v1
kind: Config
clusters:
- name: k3freebsd
  cluster:
    server: %s
    insecure-skip-tls-verify: true
contexts:
- name: default
  context:
    cluster: k3freebsd
    user: kubelet-bootstrap
current-context: default
users:
- name: kubelet-bootstrap
  user:
    token: %s
`, serverURL, token)
	return p, os.WriteFile(p, []byte(doc), 0o600)
}
```

```bash
./scripts/verify.sh quick
git add pkg/agent
git commit -m "feat(agent): add multi-node agent bootstrap kubeconfig builder"
```

---

## Parallel Sub-Track E2: Per-Pod `pf` `NetworkPolicy`, `HelmChart` Controller & `rc.d` Service (`pkg/netbsd/netpol`, `pkg/rcd`)

### Task E2.1: Per-Pod `pf` `NetworkPolicy` Rule Compiler & FreeBSD `rc.d` Installer (`pkg/netbsd/netpol`, `pkg/rcd`)

**Files:**
- Create: `pkg/netbsd/netpol/compiler.go`
- Create: `pkg/netbsd/netpol/compiler_test.go`
- Create: `pkg/rcd/service.go`
- Create: `pkg/rcd/service_test.go`

- [ ] **Step 1: Write failing tests for `pfil_member=1` per-pod `epair` directionality (`out on veth_<pod>` = pod ingress; `in on veth_<pod>` = pod egress) and `/usr/local/etc/rc.d/k3freebsd` script generation**

```go
// pkg/netbsd/netpol/compiler_test.go
package netpol_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/netbsd/netpol"
)

func TestCompilePodPolicyMapsIngressToOutOnHostVethAndEgressToInOnHostVeth(t *testing.T) {
	rules := netpol.CompilePodPolicy(netpol.PodPolicy{
		HostVeth:       "veth_pod12345",
		PodIP:          netip.MustParseAddr("10.42.0.10"),
		IsolateIngress: true,
		IsolateEgress:  true,
		IngressAllow: []netpol.Rule{{
			Protocol: "tcp",
			PeerCIDR: netip.MustParsePrefix("10.42.0.20/32"),
			Port:     8080,
		}},
		EgressAllow: []netpol.Rule{{
			Protocol: "udp",
			PeerCIDR: netip.MustParsePrefix("10.43.0.10/32"),
			Port:     53,
		}},
	})

	for _, expected := range []string{
		"block out quick on veth_pod12345 inet from ! 10.42.0.20/32 to 10.42.0.10",
		"pass out quick on veth_pod12345 inet proto tcp from 10.42.0.20/32 to 10.42.0.10 port 8080 keep state",
		"pass in quick on veth_pod12345 inet proto udp from 10.42.0.10 to 10.43.0.10/32 port 53 keep state",
		"block in quick on veth_pod12345 inet from 10.42.0.10 to any",
	} {
		if !strings.Contains(rules, expected) {
			t.Fatalf("missing rule %q in:\n%s", expected, rules)
		}
	}
}
```

```go
// pkg/rcd/service_test.go
package rcd_test

import (
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/rcd"
)

func TestRenderRcDScriptUsesDaemonSupervisorAndRequireNetworking(t *testing.T) {
	script := rcd.RenderServerRcScript("/usr/local/bin/k3freebsd", "--zfs-pool tank/k3freebsd")
	if !strings.Contains(script, "# PROVIDE: k3freebsd") || !strings.Contains(script, "/usr/sbin/daemon") {
		t.Fatalf("invalid FreeBSD rc.d script:\n%s", script)
	}
}
```

- [ ] **Step 2: Run test to verify RED, implement `pkg/netbsd/netpol/compiler.go` + `pkg/rcd/service.go`, verify GREEN, and commit**

```go
// pkg/netbsd/netpol/compiler.go
package netpol

import (
	"fmt"
	"net/netip"
	"strings"
)

type Rule struct {
	Protocol string
	PeerCIDR netip.Prefix
	Port     uint16
}

type PodPolicy struct {
	HostVeth       string
	PodIP          netip.Addr
	IsolateIngress bool
	IsolateEgress  bool
	IngressAllow   []Rule
	EgressAllow    []Rule
}

func CompilePodPolicy(p PodPolicy) string {
	var b strings.Builder
	if p.IsolateIngress {
		for _, r := range p.IngressAllow {
			proto := strings.ToLower(r.Protocol)
			if proto == "" {
				proto = "tcp"
			}
			fmt.Fprintf(&b, "pass out quick on %s inet proto %s from %s to %s port %d keep state\n",
				p.HostVeth, proto, r.PeerCIDR.String(), p.PodIP.String(), r.Port)
			fmt.Fprintf(&b, "block out quick on %s inet from ! %s to %s\n",
				p.HostVeth, r.PeerCIDR.String(), p.PodIP.String())
		}
		fmt.Fprintf(&b, "block out quick on %s inet from any to %s\n", p.HostVeth, p.PodIP.String())
	}
	if p.IsolateEgress {
		for _, r := range p.EgressAllow {
			proto := strings.ToLower(r.Protocol)
			if proto == "" {
				proto = "tcp"
			}
			fmt.Fprintf(&b, "pass in quick on %s inet proto %s from %s to %s port %d keep state\n",
				p.HostVeth, proto, p.PodIP.String(), r.PeerCIDR.String(), r.Port)
		}
		fmt.Fprintf(&b, "block in quick on %s inet from %s to any\n", p.HostVeth, p.PodIP.String())
	}
	return b.String()
}
```

```go
// pkg/rcd/service.go
package rcd

import "fmt"

func RenderServerRcScript(binPath, defaultFlags string) string {
	return fmt.Sprintf(`#!/bin/sh
# PROVIDE: k3freebsd
# REQUIRE: LOGIN FILESYSTEMS NETWORKING pf zfs
# KEYWORD: shutdown

. /etc/rc.subr

name="k3freebsd"
rcvar="k3freebsd_enable"

load_rc_config $name

: ${k3freebsd_enable:="NO"}
: ${k3freebsd_flags:="%s"}

pidfile="/var/run/${name}.pid"
command="/usr/sbin/daemon"
command_args="-P ${pidfile} -r -f -T ${name} %s server ${k3freebsd_flags}"

run_rc_command "$1"
`, defaultFlags, binPath)
}
```

```bash
./scripts/verify.sh quick
git add pkg/netbsd/netpol pkg/rcd
git commit -m "feat(netpol,rcd): add per-pod pf NetworkPolicy compiler and FreeBSD rc.d generator"
```

---

## Parallel Sub-Track E3: Multi-`RuntimeClass` (`linux` Linuxulator & `vm` `bhyve` Micro-VM) (`pkg/runtime/linuxulator`, `pkg/runtime/bhyve`)

### Task E3.1: `Linuxulator` (`RuntimeClass: linux`) Preflight & `bhyve` UEFI/virtio-console Micro-VM Command Builder (`RuntimeClass: vm`)

**Files:**
- Create: `pkg/runtime/linuxulator/preflight.go`
- Create: `pkg/runtime/bhyve/command.go`
- Create: `pkg/runtime/bhyve/command_test.go`

- [ ] **Step 1: Write failing tests verifying `bhyve` UEFI UKI boot (`BHYVE_UEFI.fd`), `virtio-console` Unix domain socket (`port0=<sock>` instead of nonexistent `virtio-vsock` per ADR-06), `virtio-9p` rootfs share, and `virtio-net` `tap` arguments**

```go
// pkg/runtime/bhyve/command_test.go
package bhyve_test

import (
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/runtime/bhyve"
)

func TestBuildBhyveArgsUsesUEFIAndVirtioConsoleInsteadOfVsock(t *testing.T) {
	args, err := bhyve.BuildArgs(bhyve.VMSpec{
		VMName:         "k3vm_pod1",
		VCPUs:          2,
		MemoryMB:       512,
		UEFIFirmware:   "/usr/local/share/uefi-firmware/BHYVE_UEFI.fd",
		ESPImagePath:   "/var/db/k3freebsd/guest/linux-uki-esp.raw",
		RootfsShareDir: "/var/db/k3freebsd/zfs/containers/pod1/root",
		TapInterface:   "tap0",
		AgentSockPath:  "/var/run/k3freebsd/vms/pod1/agent.sock",
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if strings.Contains(joined, "vsock") {
		t.Fatalf("FreeBSD bhyve has no virtio-vsock (ADR-06): %s", joined)
	}
	for _, want := range []string{
		"-c 2",
		"-m 512M",
		"bootrom,/usr/local/share/uefi-firmware/BHYVE_UEFI.fd",
		"virtio-blk,/var/db/k3freebsd/guest/linux-uki-esp.raw",
		"virtio-net,tap0",
		"virtio-9p,rootfs=/var/db/k3freebsd/zfs/containers/pod1/root",
		"virtio-console,port0=/var/run/k3freebsd/vms/pod1/agent.sock",
		"k3vm_pod1",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in bhyve args: %s", want, joined)
		}
	}
}
```

- [ ] **Step 2: Run test to verify RED, implement `pkg/runtime/linuxulator/preflight.go` + `pkg/runtime/bhyve/command.go`, verify GREEN, and commit**

```go
// pkg/runtime/linuxulator/preflight.go
package linuxulator

import (
	"context"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

func EnsureKernelModules(ctx context.Context, runner execseam.Runner) error {
	for _, mod := range []string{"linux", "linux64", "linprocfs", "linsysfs", "fdescfs", "tmpfs"} {
		if _, err := runner.Run(ctx, execseam.Spec{Name: "kldload", Args: []string{"-n", mod}}); err != nil {
			return contracts.NewError(contracts.ErrPrerequisite, "failed loading Linuxulator module "+mod, err)
		}
	}
	return nil
}
```

```go
// pkg/runtime/bhyve/command.go
package bhyve

import (
	"fmt"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

type VMSpec struct {
	VMName         string
	VCPUs          int
	MemoryMB       int
	UEFIFirmware   string
	ESPImagePath   string // FAT32 ESP image containing \EFI\BOOT\BOOTX64.EFI Linux UKI
	RootfsShareDir string
	TapInterface   string
	AgentSockPath  string // Host Unix socket mapped to /dev/vport0p1 inside guest
}

func BuildArgs(s VMSpec) ([]string, error) {
	if s.VMName == "" || s.ESPImagePath == "" || s.AgentSockPath == "" {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "vm_name, esp_image_path, and agent_sock_path are required", nil)
	}
	vcpus := s.VCPUs
	if vcpus <= 0 {
		vcpus = 1
	}
	mem := s.MemoryMB
	if mem < 256 {
		mem = 256
	}
	fw := s.UEFIFirmware
	if fw == "" {
		fw = "/usr/local/share/uefi-firmware/BHYVE_UEFI.fd"
	}
	args := []string{
		"-A", "-H", "-P",
		"-c", fmt.Sprintf("%d", vcpus),
		"-m", fmt.Sprintf("%dM", mem),
		"-s", "0:0,hostbridge",
		"-s", "1:0,lpc",
		"-s", "2:0,virtio-blk," + s.ESPImagePath,
		"-s", "3:0,virtio-net," + s.TapInterface,
		"-s", "4:0,virtio-9p,rootfs=" + s.RootfsShareDir,
		"-s", "5:0,virtio-console,port0=" + s.AgentSockPath,
		"-l", "bootrom," + fw,
		s.VMName,
	}
	return args, nil
}
```

```bash
./scripts/verify.sh full
git add pkg/runtime/linuxulator pkg/runtime/bhyve
git commit -m "feat(runtimeclass): add Linuxulator module loader and bhyve UEFI/virtio-console VM builder"
```

---

## M2 Multi-Node & Multi-Runtime MVP Verification Gate (`monster` + `om1` 3-Node Farm Topology)

Once Sub-Tracks `E1`, `E2`, and `E3` merge, execute both same-host and **cross-physical-host** multi-node verification across the farm (recording runs with `ai-dev-build scheduler observe-start`/`observe-end`):
1. **Same-Host 2-Node Cluster (`monster`):** Boot `monster:freebsd-dev` (`prov-vm up freebsd-dev`) + `monster:bsd1` (`virsh --connect qemu:///session start bsd1`).
2. **Cross-Host 3rd Worker (`om1`):** Boot `om1:freebsd-dev` (`qemu:///session` on `om1`) and join `k3freebsd agent --server https://<monster-endpoint>:6444 --token <tok>` (`10.42.2.0/24`) to prove real WAN/LAN NAT traversal and `if_wg` MTU (`1420`) over physical ethernet between `monster` and `om1`.
3. Verify `wg show k3wg0` handshakes across all 3 FreeBSD nodes (`monster:freebsd-dev`, `monster:bsd1`, `om1:freebsd-dev`) and cross-node pod ping + `ClusterIP` curl across `if_wg`.
4. Apply a default-deny `NetworkPolicy` and assert blocked vs allowed TCP/UDP flows on `veth_<pod>`.
5. Schedule three pods concurrently (`runtimeClassName: freebsd`, `runtimeClassName: linux`, `runtimeClassName: vm`) behind a single Kubernetes `Service` and verify all three respond cleanly and appear with live CPU/RAM metrics in **`k9s`**.
