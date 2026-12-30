# Track C: FreeBSD VNET, IPAM, `k3lo0` Host-VIP Routing & `pf(4)` Service Proxy Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use `superpowers:subagent-driven-development` or `superpowers:executing-plans` to implement this plan task-by-task. Runs **in parallel** with Tracks A, B, and D after Wave 0 (`00-MASTER-ARCHITECTURE-AND-CONTRACTS.md` `Task 0.1`) is committed.

**Goal:** Implement `contracts.NetworkBackend` on FreeBSD 14.3/15.x: crash-safe node `/24` Pod IPAM, `k3fbsd0` bridge + VNET `epair` lifecycle, `k3lo0` cloned loopback interface solving FreeBSD `pf_lb.c`'s `PF_IN`-only `rdr` limitation for host-originated `ClusterIP` traffic, and atomic `pfctl -a "k3freebsd/*"` translation/filter reconciliation (`ClusterIP`, `NodePort`, hairpin NAT, pod egress SNAT).

**Architecture:**
1. `pkg/netbsd/ipam`: Thread-safe, atomic JSON-persisted IPv4 allocator carving pod `/24` addresses while reserving `.0` (network), `.1` (bridge gateway), and `.255` (broadcast).
2. `pkg/netbsd/vnet`: Loads `if_bridge`/`pf`, enforces `net.inet.ip.forwarding=1`, `net.link.bridge.pfil_member=1`, `net.link.bridge.pfil_bridge=0`, `net.pf.filter_local=1`, creates `k3fbsd0` (`10.42.0.1/24`) and `k3lo0` (`ifconfig lo create name k3lo0`), and attaches/detaches per-pod `epair` pairs (`veth_<8char>` on host bridge <-> `eth0` + `lo0 127.0.0.1/8` + default route inside pod VNET jail).
3. `pkg/netbsd/pf` & `pkg/netbsd/proxy`: Non-destructively ensures `# BEGIN k3freebsd` anchor delegation in `/etc/pf.conf`, binds active `ClusterIP/32` aliases onto `k3lo0` (unaffected by `set skip on lo0`), emits pure `rdr` rules (without `pass`, preserving Wave-2 `NetworkPolicy` filtering per ADR-02) + hairpin NAT (`nat on k3fbsd0 from <pod_cidr> to <pod_cidr> -> (k3fbsd0)`), validates via `pfctl -nf -`, and reloads sub-anchors atomically.

**Tech Stack:** Go `1.26.0` (`CGO_ENABLED=0`), `net/netip`, FreeBSD base `ifconfig(8)`, `jexec(8)`, `route(8)`, `sysctl(8)`, `kldload(8)`, `pfctl(8)`.

## Global Constraints

- **Exclusive Owned Paths:** `pkg/netbsd/ipam/**`, `pkg/netbsd/sysctl/**`, `pkg/netbsd/vnet/**`, `pkg/netbsd/pf/**`, `pkg/netbsd/proxy/**`, `pkg/netbsd/engine.go`, `pkg/netbsd/engine_test.go`.
- **Host `pf.conf` Non-Clobber Rule:** Never overwrite user rules in `/etc/pf.conf`; maintain FreeBSD's mandatory section order (`Translation` anchors before `Filter` anchors) and always dry-run validate rulesets before live load.
- **Anchor Name Length Limit:** FreeBSD `pf` anchor component names must be `< 64` characters (`k3freebsd/svc-<16char_sha256>`).

---

### Task C1: Persistent Crash-Safe Pod IPAM (`pkg/netbsd/ipam`)

**Files:**
- Create: `pkg/netbsd/ipam/allocator.go`
- Create: `pkg/netbsd/ipam/allocator_test.go`

**Interfaces:**
- Consumes: `contracts` (`ErrInvalidSpec`, `ErrResourceExhausted`)
- Produces:
  - `ipam.Allocator` (`NewAllocator(cidr netip.Prefix, stateFile string) (*Allocator, error)`, `Allocate(podUID string) (podIP netip.Addr, gwIP netip.Addr, err error)`, `Release(podUID string) error`, `Lookup(podUID string) (netip.Addr, bool)`)

- [ ] **Step 1: Write failing tests for boundary allocation (skip `.0`, `.1`, `.255`), idempotency, exhaustion, persistence across restart, and 50-goroutine concurrency**

```go
// pkg/netbsd/ipam/allocator_test.go
package ipam_test

import (
	"fmt"
	"net/netip"
	"path/filepath"
	"sync"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/netbsd/ipam"
)

func TestAllocatorSkipsGatewayPersistsAndHandlesExhaustion(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "ipam.json")
	// /29 = .0 (net), .1 (gw), .2..6 (5 usable hosts), .7 (broadcast)
	alloc, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/29"), statePath)
	if err != nil {
		t.Fatal(err)
	}

	ip1, gw, err := alloc.Allocate("pod-a")
	if err != nil {
		t.Fatal(err)
	}
	if gw.String() != "10.42.0.1" || ip1.String() != "10.42.0.2" {
		t.Fatalf("got ip=%s gw=%s, want 10.42.0.2 / 10.42.0.1", ip1, gw)
	}
	// Idempotent replay for same podUID
	ip1Replay, _, err := alloc.Allocate("pod-a")
	if err != nil || ip1Replay != ip1 {
		t.Fatalf("idempotent replay failed: %v %v", ip1Replay, err)
	}

	for i := 2; i <= 5; i++ {
		if _, _, err := alloc.Allocate(fmt.Sprintf("pod-%d", i)); err != nil {
			t.Fatalf("slot %d failed: %v", i, err)
		}
	}
	// 6th distinct pod must hit ErrResourceExhausted (not allocate .7 broadcast!)
	if _, _, err := alloc.Allocate("pod-overflow"); !contracts.HasCode(err, contracts.ErrResourceExhausted) {
		t.Fatalf("expected ErrResourceExhausted, got %v", err)
	}

	// Reload from disk preserves leases
	reloaded, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/29"), statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := reloaded.Lookup("pod-a"); !ok || got != ip1 {
		t.Fatalf("persisted lookup failed: %v %v", got, ok)
	}
}

func TestAllocatorConcurrentUniqueness(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "ipam-race.json")
	alloc, err := ipam.NewAllocator(netip.MustParsePrefix("10.42.0.0/24"), statePath)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := make(map[netip.Addr]string)
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			uid := fmt.Sprintf("pod-%d", n)
			ip, _, err := alloc.Allocate(uid)
			if err != nil {
				t.Errorf("allocate %s: %v", uid, err)
				return
			}
			mu.Lock()
			if prev, dup := seen[ip]; dup {
				t.Errorf("duplicate IP %s assigned to %s and %s", ip, prev, uid)
			}
			seen[ip] = uid
			mu.Unlock()
		}(i)
	}
	wg.Wait()
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/netbsd/ipam/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/netbsd/ipam/allocator.go`**

```go
// pkg/netbsd/ipam/allocator.go
package ipam

import (
	"encoding/binary"
	"encoding/json"
	"net/netip"
	"os"
	"path/filepath"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

type Allocator struct {
	mu        sync.Mutex
	prefix    netip.Prefix
	gateway   netip.Addr
	firstHost uint32
	lastHost  uint32
	stateFile string
	byPod     map[string]netip.Addr
	byIP      map[netip.Addr]string
}

func NewAllocator(cidr netip.Prefix, stateFile string) (*Allocator, error) {
	masked := cidr.Masked()
	if !masked.Addr().Is4() || masked.Bits() > 30 {
		return nil, contracts.NewError(contracts.ErrInvalidSpec, "IPv4 prefix <= /30 required", nil)
	}
	b := masked.Addr().As4()
	base := binary.BigEndian.Uint32(b[:])
	hostBits := 32 - masked.Bits()
	bcast := base | ((uint32(1) << hostBits) - 1)

	var gwBytes [4]byte
	binary.BigEndian.PutUint32(gwBytes[:], base+1)

	a := &Allocator{
		prefix:    masked,
		gateway:   netip.AddrFrom4(gwBytes),
		firstHost: base + 2,
		lastHost:  bcast - 1,
		stateFile: stateFile,
		byPod:     make(map[string]netip.Addr),
		byIP:      make(map[netip.Addr]string),
	}
	if err := a.load(); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *Allocator) Gateway() netip.Addr  { return a.gateway }
func (a *Allocator) Prefix() netip.Prefix { return a.prefix }

func (a *Allocator) Allocate(podUID string) (netip.Addr, netip.Addr, error) {
	if podUID == "" {
		return netip.Addr{}, netip.Addr{}, contracts.NewError(contracts.ErrInvalidSpec, "podUID required", nil)
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if existing, ok := a.byPod[podUID]; ok {
		return existing, a.gateway, nil
	}
	for cur := a.firstHost; cur <= a.lastHost; cur++ {
		var raw [4]byte
		binary.BigEndian.PutUint32(raw[:], cur)
		cand := netip.AddrFrom4(raw)
		if _, taken := a.byIP[cand]; !taken {
			a.byPod[podUID] = cand
			a.byIP[cand] = podUID
			if err := a.saveLocked(); err != nil {
				delete(a.byPod, podUID)
				delete(a.byIP, cand)
				return netip.Addr{}, netip.Addr{}, err
			}
			return cand, a.gateway, nil
		}
	}
	return netip.Addr{}, netip.Addr{}, contracts.NewError(contracts.ErrResourceExhausted, "pod CIDR exhausted", nil)
}

func (a *Allocator) Release(podUID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	ip, ok := a.byPod[podUID]
	if !ok {
		return nil
	}
	delete(a.byPod, podUID)
	delete(a.byIP, ip)
	return a.saveLocked()
}

func (a *Allocator) Lookup(podUID string) (netip.Addr, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ip, ok := a.byPod[podUID]
	return ip, ok
}

func (a *Allocator) load() error {
	if a.stateFile == "" {
		return nil
	}
	raw, err := os.ReadFile(a.stateFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var disk map[string]string
	if err := json.Unmarshal(raw, &disk); err != nil {
		return contracts.NewError(contracts.ErrInvalidSpec, "corrupt IPAM state file", err)
	}
	for uid, ipStr := range disk {
		ip, err := netip.ParseAddr(ipStr)
		if err != nil {
			return contracts.NewError(contracts.ErrInvalidSpec, "invalid persisted IP", err)
		}
		a.byPod[uid] = ip
		a.byIP[ip] = uid
	}
	return nil
}

func (a *Allocator) saveLocked() error {
	if a.stateFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(a.stateFile), 0o750); err != nil {
		return err
	}
	disk := make(map[string]string, len(a.byPod))
	for uid, ip := range a.byPod {
		disk[uid] = ip.String()
	}
	raw, err := json.MarshalIndent(disk, "", "  ")
	if err != nil {
		return err
	}
	tmp := a.stateFile + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.stateFile)
}
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/netbsd/ipam
git commit -m "feat(ipam): add crash-safe persistent node /24 pod IP allocator"
```

---

### Task C2: VNET Bridge (`k3fbsd0`), Host VIP Loopback (`k3lo0`) & `epair` Lifecycle (`pkg/netbsd/vnet`)

**Files:**
- Create: `pkg/netbsd/vnet/manager.go`
- Create: `pkg/netbsd/vnet/manager_test.go`

**Interfaces:**
- Consumes: `execseam.Runner`, `contracts.PodNetworkAllocation`
- Produces:
  - `vnet.Manager` (`EnsureHostInterfaces(ctx) error`, `AttachPod(ctx, podUID, jailName string, podIP, gwIP netip.Addr, prefixBits, mtu int) (*contracts.PodNetworkAllocation, error)`, `DetachPod(ctx, hostIfName string) error`, `SyncLoopbackVIPs(ctx, vips []netip.Addr) error`)

- [ ] **Step 1: Write failing tests verifying sysctls, `k3fbsd0` + `k3lo0` creation, `epair` VNET setup (`lo0 127.0.0.1/8` + default route), and rollback on `jexec` failure**

```go
// pkg/netbsd/vnet/manager_test.go
package vnet_test

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/netbsd/vnet"
)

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
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/netbsd/vnet/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/netbsd/vnet/manager.go`**

```go
// pkg/netbsd/vnet/manager.go
package vnet

import (
	"context"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
)

type Manager struct {
	mu          sync.Mutex
	runner      execseam.Runner
	bridgeName  string
	loCloneName string
	bridgeCIDR  netip.Prefix
	activeVIPs  map[netip.Addr]struct{}
}

func NewManager(runner execseam.Runner, bridgeName, loCloneName string, bridgeCIDR netip.Prefix) *Manager {
	return &Manager{
		runner:      runner,
		bridgeName:  bridgeName,
		loCloneName: loCloneName,
		bridgeCIDR:  bridgeCIDR,
		activeVIPs:  make(map[netip.Addr]struct{}),
	}
}

func (m *Manager) EnsureHostInterfaces(ctx context.Context) error {
	for _, mod := range []string{"if_bridge", "if_epair", "pf"} {
		_, _ = m.runner.Run(ctx, execseam.Spec{Name: "kldload", Args: []string{"-n", mod}})
	}
	for _, kv := range []string{
		"net.inet.ip.forwarding=1",
		"net.link.bridge.pfil_member=1",
		"net.link.bridge.pfil_bridge=0",
		"net.pf.filter_local=1",
	} {
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "sysctl", Args: []string{kv}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "sysctl failed: "+kv, err)
		}
	}

	if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{m.bridgeName}}); err != nil {
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{"bridge", "create", "name", m.bridgeName}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "failed creating bridge "+m.bridgeName, err)
		}
	}
	if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{m.bridgeName, "inet", m.bridgeCIDR.String(), "up"}}); err != nil {
		return contracts.NewError(contracts.ErrNetworkSetup, "failed assigning bridge CIDR", err)
	}

	// Dedicated loopback clone k3lo0 (ADR-01: unaffected by `set skip on lo0`, forces host->ClusterIP into PF_IN)
	if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{m.loCloneName}}); err != nil {
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{"lo", "create", "name", m.loCloneName}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "failed creating loopback clone "+m.loCloneName, err)
		}
	}
	_, _ = m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{m.loCloneName, "up"}})
	return nil
}

func HostVethName(podUID string) string {
	var clean strings.Builder
	for _, r := range podUID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			clean.WriteRune(r)
		}
	}
	s := clean.String()
	if len(s) > 8 {
		s = s[:8]
	}
	return "veth_" + s
}

func (m *Manager) AttachPod(ctx context.Context, podUID, jailName string, podIP, gwIP netip.Addr, prefixBits, mtu int) (*contracts.PodNetworkAllocation, error) {
	res, err := m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{"epair", "create"}})
	if err != nil {
		return nil, contracts.NewError(contracts.ErrNetworkSetup, "ifconfig epair create failed", err)
	}
	epairA := strings.TrimSpace(res.Stdout)
	if !strings.HasSuffix(epairA, "a") {
		return nil, contracts.NewError(contracts.ErrNetworkSetup, "unexpected epair name: "+epairA, nil)
	}
	epairB := strings.TrimSuffix(epairA, "a") + "b"
	hostIf := HostVethName(podUID)
	mtuStr := strconv.Itoa(mtu)

	rollback := func() {
		_, _ = m.runner.Run(context.Background(), execseam.Spec{Name: "ifconfig", Args: []string{hostIf, "destroy"}})
		_, _ = m.runner.Run(context.Background(), execseam.Spec{Name: "ifconfig", Args: []string{epairA, "destroy"}})
	}

	steps := [][]string{
		{"ifconfig", epairA, "name", hostIf, "mtu", mtuStr, "up"},
		{"ifconfig", m.bridgeName, "addm", hostIf, "up"},
		{"ifconfig", epairB, "vnet", jailName},
		{"jexec", jailName, "ifconfig", epairB, "name", "eth0"},
		{"jexec", jailName, "ifconfig", "lo0", "inet", "127.0.0.1/8", "up"},
		{"jexec", jailName, "ifconfig", "eth0", "inet", fmt.Sprintf("%s/%d", podIP.String(), prefixBits), "mtu", mtuStr, "up"},
		{"jexec", jailName, "route", "-4", "add", "-net", "0.0.0.0/0", gwIP.String()},
	}
	for _, s := range steps {
		if _, err := m.runner.Run(ctx, execseam.Spec{Name: s[0], Args: s[1:]}); err != nil {
			rollback()
			return nil, contracts.NewError(contracts.ErrNetworkSetup, "VNET step failed: "+strings.Join(s, " "), err)
		}
	}

	return &contracts.PodNetworkAllocation{
		PodUID:     podUID,
		PodIP:      podIP,
		PodPrefix:  netip.PrefixFrom(podIP, prefixBits),
		GatewayIP:  gwIP,
		BridgeName: m.bridgeName,
		HostIfName: hostIf,
		JailIfName: "eth0",
		MTU:        mtu,
	}, nil
}

func (m *Manager) DetachPod(ctx context.Context, hostIfName string) error {
	if hostIfName == "" {
		return nil
	}
	_, _ = m.runner.Run(ctx, execseam.Spec{Name: "ifconfig", Args: []string{hostIfName, "destroy"}})
	return nil
}

func (m *Manager) SyncLoopbackVIPs(ctx context.Context, desired []netip.Addr) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	want := make(map[netip.Addr]struct{}, len(desired))
	for _, ip := range desired {
		if ip.IsValid() && ip.Is4() {
			want[ip] = struct{}{}
			if _, exists := m.activeVIPs[ip]; !exists {
				if _, err := m.runner.Run(ctx, execseam.Spec{
					Name: "ifconfig",
					Args: []string{m.loCloneName, "inet", ip.String() + "/32", "alias"},
				}); err != nil {
					return contracts.NewError(contracts.ErrNetworkSetup, "failed adding VIP alias on "+m.loCloneName, err)
				}
				m.activeVIPs[ip] = struct{}{}
			}
		}
	}
	for ip := range m.activeVIPs {
		if _, keep := want[ip]; !keep {
			_, _ = m.runner.Run(ctx, execseam.Spec{
				Name: "ifconfig",
				Args: []string{m.loCloneName, "inet", ip.String(), "-alias"},
			})
			delete(m.activeVIPs, ip)
		}
	}
	return nil
}
```

- [ ] **Step 4: Run verify gate**

Run: `./scripts/verify.sh quick`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add pkg/netbsd/vnet
git commit -m "feat(vnet): add k3fbsd0 bridge, k3lo0 VIP loopback clone, and epair lifecycle"
```

---

### Task C3: `pf(4)` Anchor Compiler, Service `EndpointSlice` Proxier & `NetworkBackend` Engine (`pkg/netbsd/pf`, `pkg/netbsd/engine.go`)

**Files:**
- Create: `pkg/netbsd/pf/compiler.go`
- Create: `pkg/netbsd/pf/compiler_test.go`
- Create: `pkg/netbsd/engine.go`
- Create: `pkg/netbsd/engine_test.go`

**Interfaces:**
- Consumes: `contracts.NetworkBackend`, `contracts.ServicePortRule`, `ipam.Allocator`, `vnet.Manager`, `execseam.Runner`
- Produces:
  - `pf.RenderBaseRules(extIf, bridgeIf, loIf string, podCIDR, clusterPodCIDR, serviceCIDR netip.Prefix) string`
  - `pf.RenderServiceRules(rules []contracts.ServicePortRule, nodeIP netip.Addr) string`
  - `pf.EnsureRootAnchorBlock(existingPfConf string) string` (inserts `nat-anchor` / `rdr-anchor` before first filter rule!)
  - `netbsd.NewEngine(cfg netbsd.Config, runner execseam.Runner) (*netbsd.Engine, error)` (implements `contracts.NetworkBackend`)

- [ ] **Step 1: Write failing tests verifying FreeBSD `pf.conf` section ordering, pure `rdr` (no `rdr pass`), hairpin NAT, `sticky-address`, and 0-endpoint skipping**

```go
// pkg/netbsd/pf/compiler_test.go
package pf_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/netbsd/pf"
)

func TestEnsureRootAnchorBlockPlacesTranslationBeforeFilterRules(t *testing.T) {
	hostPf := "set skip on lo0\nblock in all\npass out all keep state\n"
	patched := pf.EnsureRootAnchorBlock(hostPf)
	natIdx := strings.Index(patched, `nat-anchor "k3freebsd/*"`)
	blockIdx := strings.Index(patched, "block in all")
	filterAnchorIdx := strings.Index(patched, "\nanchor \"k3freebsd/*\"")
	if natIdx == -1 || natIdx > blockIdx || filterAnchorIdx < blockIdx {
		t.Fatalf("invalid FreeBSD pf.conf ordering:\n%s", patched)
	}
	// Idempotent second call
	if pf.EnsureRootAnchorBlock(patched) != patched {
		t.Fatal("EnsureRootAnchorBlock is not idempotent")
	}
}

func TestRenderServiceRulesEmitsPureRdrWithoutPassAndSkipsEmptyEndpoints(t *testing.T) {
	rules := pf.RenderServiceRules([]contracts.ServicePortRule{
		{
			Name:       "default/web:http",
			Protocol:   "tcp",
			ClusterIP:  netip.MustParseAddr("10.43.0.25"),
			Port:       80,
			TargetPort: 8080,
			NodePort:   30080,
			Endpoints:  []netip.Addr{netip.MustParseAddr("10.42.0.10"), netip.MustParseAddr("10.42.0.11")},
			Sticky:     true,
		},
		{
			Name:       "default/empty:http",
			Protocol:   "tcp",
			ClusterIP:  netip.MustParseAddr("10.43.0.99"),
			Port:       80,
			TargetPort: 8080,
			Endpoints:  nil,
		},
	}, netip.MustParseAddr("192.168.122.50"))

	if strings.Contains(rules, "rdr pass") {
		t.Fatalf("must NOT emit 'rdr pass' (breaks NetworkPolicy per ADR-02):\n%s", rules)
	}
	if !strings.Contains(rules, "rdr inet proto tcp from any to 10.43.0.25 port 80 -> { 10.42.0.10, 10.42.0.11 } round-robin sticky-address port 8080") {
		t.Fatalf("missing ClusterIP rdr:\n%s", rules)
	}
	if !strings.Contains(rules, "rdr inet proto tcp from any to 192.168.122.50 port 30080 -> { 10.42.0.10, 10.42.0.11 } round-robin sticky-address port 8080") {
		t.Fatalf("missing NodePort rdr:\n%s", rules)
	}
	if strings.Contains(rules, "10.43.0.99") {
		t.Fatalf("must skip 0-endpoint service:\n%s", rules)
	}
}
```

```go
// pkg/netbsd/engine_test.go
package netbsd_test

import (
	"context"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/netbsd"
)

func TestEngineLifecycleAndServiceReconcile(t *testing.T) {
	tmp := t.TempDir()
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
		PfConfPath:     filepath.Join(tmp, "pf.conf"),
		MTU:            1420,
	}, fake)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.Preflight(context.Background()); err != nil {
		t.Fatalf("Preflight failed: %v", err)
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
}
```

- [ ] **Step 2: Run test to verify RED**

Run: `go test ./pkg/netbsd/... -v`
Expected: FAIL (`cannot find package`).

- [ ] **Step 3: Implement `pkg/netbsd/pf/compiler.go` and `pkg/netbsd/engine.go`**

```go
// pkg/netbsd/pf/compiler.go
package pf

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"

	"github.com/bsommers/k3freebsd/pkg/contracts"
)

const (
	beginTransMarker  = "# BEGIN k3freebsd-translation"
	endTransMarker    = "# END k3freebsd-translation"
	beginFilterMarker = "# BEGIN k3freebsd-filter"
	endFilterMarker   = "# END k3freebsd-filter"
)

func EnsureRootAnchorBlock(existing string) string {
	if strings.Contains(existing, `rdr-anchor "k3freebsd/*"`) && strings.Contains(existing, `anchor "k3freebsd/*"`) {
		return existing
	}
	transBlock := strings.Join([]string{
		beginTransMarker,
		`nat-anchor "k3freebsd/*"`,
		`rdr-anchor "k3freebsd/*"`,
		endTransMarker,
	}, "\n")
	filterBlock := strings.Join([]string{
		beginFilterMarker,
		`anchor "k3freebsd/*"`,
		endFilterMarker,
	}, "\n")

	lines := strings.Split(strings.TrimRight(existing, "\n"), "\n")
	insertIdx := len(lines)
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "block ") || strings.HasPrefix(trimmed, "pass ") || strings.HasPrefix(trimmed, "anchor ") {
			insertIdx = i
			break
		}
	}

	var out []string
	if insertIdx < len(lines) {
		out = append(out, lines[:insertIdx]...)
		out = append(out, transBlock)
		out = append(out, lines[insertIdx:]...)
	} else {
		if existing != "" {
			out = append(out, lines...)
		}
		out = append(out, transBlock)
	}
	out = append(out, filterBlock)
	return strings.Join(out, "\n") + "\n"
}

func RenderBaseRules(extIf, bridgeIf, loIf string, nodePodCIDR, clusterPodCIDR, serviceCIDR netip.Prefix) string {
	var b strings.Builder
	// Translation rules first (FreeBSD pf section order)
	// 1. Hairpin NAT: Pod -> ClusterIP -> Pod on same bridge
	fmt.Fprintf(&b, "nat on %s inet from %s to %s -> (%s)\n", bridgeIf, nodePodCIDR.String(), nodePodCIDR.String(), bridgeIf)
	// 2. Host -> k3lo0 VIP source rewrite so reply returns via host
	fmt.Fprintf(&b, "nat on %s inet from (%s) to %s -> (%s)\n", bridgeIf, loIf, clusterPodCIDR.String(), bridgeIf)
	// 3. External pod egress masquerade (skip internal cluster traffic)
	if extIf != "" {
		fmt.Fprintf(&b, "nat on %s inet from %s to ! { %s, %s } -> (%s)\n",
			extIf, nodePodCIDR.String(), clusterPodCIDR.String(), serviceCIDR.String(), extIf)
	}
	// Filter rules second
	fmt.Fprintf(&b, "pass quick on %s inet all keep state\n", loIf)
	fmt.Fprintf(&b, "pass on %s inet all keep state\n", bridgeIf)
	return b.String()
}

func RenderServiceRules(rules []contracts.ServicePortRule, nodeIP netip.Addr) string {
	sorted := append([]contracts.ServicePortRule(nil), rules...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })

	var rdrLines []string
	var passLines []string

	for _, r := range sorted {
		if len(r.Endpoints) == 0 {
			continue
		}
		proto := strings.ToLower(r.Protocol)
		if proto != "udp" {
			proto = "tcp"
		}
		eps := make([]string, 0, len(r.Endpoints))
		for _, ep := range r.Endpoints {
			if ep.IsValid() && ep.Is4() {
				eps = append(eps, ep.String())
			}
		}
		if len(eps) == 0 {
			continue
		}
		pool := "{ " + strings.Join(eps, ", ") + " } round-robin"
		if r.Sticky {
			pool += " sticky-address"
		}
		if r.ClusterIP.IsValid() && r.ClusterIP.Is4() {
			rdrLines = append(rdrLines, fmt.Sprintf("rdr inet proto %s from any to %s port %d -> %s port %d",
				proto, r.ClusterIP.String(), r.Port, pool, r.TargetPort))
		}
		if r.NodePort > 0 && nodeIP.IsValid() && nodeIP.Is4() {
			rdrLines = append(rdrLines, fmt.Sprintf("rdr inet proto %s from any to %s port %d -> %s port %d",
				proto, nodeIP.String(), r.NodePort, pool, r.TargetPort))
		}
		for _, ep := range eps {
			passLines = append(passLines, fmt.Sprintf("pass inet proto %s from any to %s port %d keep state",
				proto, ep, r.TargetPort))
		}
	}

	var b strings.Builder
	for _, l := range rdrLines {
		b.WriteString(l + "\n")
	}
	for _, l := range passLines {
		b.WriteString(l + "\n")
	}
	return b.String()
}
```

```go
// pkg/netbsd/engine.go
package netbsd

import (
	"bytes"
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"sync"

	"github.com/bsommers/k3freebsd/pkg/contracts"
	"github.com/bsommers/k3freebsd/pkg/execseam"
	"github.com/bsommers/k3freebsd/pkg/netbsd/ipam"
	"github.com/bsommers/k3freebsd/pkg/netbsd/pf"
	"github.com/bsommers/k3freebsd/pkg/netbsd/vnet"
)

type Config struct {
	ExtInterface   string
	BridgeName     string
	LoopbackClone  string
	NodeIP         netip.Addr
	NodePodCIDR    netip.Prefix
	ClusterPodCIDR netip.Prefix
	ServiceCIDR    netip.Prefix
	StateDir       string
	PfConfPath     string
	MTU            int
}

type Engine struct {
	mu      sync.Mutex
	cfg     Config
	runner  execseam.Runner
	ipam    *ipam.Allocator
	vnetMgr *vnet.Manager
	podIfs  map[string]string
}

func NewEngine(cfg Config, runner execseam.Runner) (*Engine, error) {
	if cfg.BridgeName == "" {
		cfg.BridgeName = "k3fbsd0"
	}
	if cfg.LoopbackClone == "" {
		cfg.LoopbackClone = "k3lo0"
	}
	if cfg.PfConfPath == "" {
		cfg.PfConfPath = "/etc/pf.conf"
	}
	if cfg.MTU <= 0 {
		cfg.MTU = 1420
	}
	alloc, err := ipam.NewAllocator(cfg.NodePodCIDR, filepath.Join(cfg.StateDir, "ipam.json"))
	if err != nil {
		return nil, err
	}
	bridgeCIDR := netip.PrefixFrom(alloc.Gateway(), cfg.NodePodCIDR.Bits())
	return &Engine{
		cfg:     cfg,
		runner:  runner,
		ipam:    alloc,
		vnetMgr: vnet.NewManager(runner, cfg.BridgeName, cfg.LoopbackClone, bridgeCIDR),
		podIfs:  make(map[string]string),
	}, nil
}

func (e *Engine) Preflight(ctx context.Context) error {
	if err := e.vnetMgr.EnsureHostInterfaces(ctx); err != nil {
		return err
	}
	existing, _ := os.ReadFile(e.cfg.PfConfPath)
	patched := pf.EnsureRootAnchorBlock(string(existing))
	if patched != string(existing) {
		if err := os.MkdirAll(filepath.Dir(e.cfg.PfConfPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(e.cfg.PfConfPath, []byte(patched), 0o644); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "failed updating pf.conf anchor block", err)
		}
		if _, err := e.runner.Run(ctx, execseam.Spec{Name: "pfctl", Args: []string{"-f", e.cfg.PfConfPath}}); err != nil {
			return contracts.NewError(contracts.ErrNetworkSetup, "pfctl reload root pf.conf failed", err)
		}
	}
	baseRules := pf.RenderBaseRules(e.cfg.ExtInterface, e.cfg.BridgeName, e.cfg.LoopbackClone,
		e.cfg.NodePodCIDR, e.cfg.ClusterPodCIDR, e.cfg.ServiceCIDR)
	return e.loadAnchor(ctx, "k3freebsd/base", baseRules)
}

func (e *Engine) SetupPodNetwork(ctx context.Context, podUID, jailIDOrName string) (*contracts.PodNetworkAllocation, error) {
	podIP, gwIP, err := e.ipam.Allocate(podUID)
	if err != nil {
		return nil, err
	}
	alloc, err := e.vnetMgr.AttachPod(ctx, podUID, jailIDOrName, podIP, gwIP, e.cfg.NodePodCIDR.Bits(), e.cfg.MTU)
	if err != nil {
		_ = e.ipam.Release(podUID)
		return nil, err
	}
	e.mu.Lock()
	e.podIfs[podUID] = alloc.HostIfName
	e.mu.Unlock()
	return alloc, nil
}

func (e *Engine) TeardownPodNetwork(ctx context.Context, podUID string) error {
	e.mu.Lock()
	hostIf := e.podIfs[podUID]
	delete(e.podIfs, podUID)
	e.mu.Unlock()

	if hostIf == "" {
		hostIf = vnet.HostVethName(podUID)
	}
	_ = e.vnetMgr.DetachPod(ctx, hostIf)
	return e.ipam.Release(podUID)
}

func (e *Engine) ReconcileServices(ctx context.Context, rules []contracts.ServicePortRule) error {
	var vips []netip.Addr
	for _, r := range rules {
		if len(r.Endpoints) > 0 && r.ClusterIP.IsValid() {
			vips = append(vips, r.ClusterIP)
		}
	}
	if err := e.vnetMgr.SyncLoopbackVIPs(ctx, vips); err != nil {
		return err
	}
	rendered := pf.RenderServiceRules(rules, e.cfg.NodeIP)
	return e.loadAnchor(ctx, "k3freebsd/services", rendered)
}

func (e *Engine) loadAnchor(ctx context.Context, anchor, rules string) error {
	if strings.TrimSpace(rules) == "" {
		_, _ = e.runner.Run(ctx, execseam.Spec{Name: "pfctl", Args: []string{"-a", anchor, "-F", "all"}})
		return nil
	}
	if _, err := e.runner.Run(ctx, execseam.Spec{
		Name:  "pfctl",
		Args:  []string{"-nf", "-"},
		Stdin: bytes.NewBufferString(rules),
	}); err != nil {
		return contracts.NewError(contracts.ErrNetworkSetup, "pfctl syntax validation failed for "+anchor, err)
	}
	if _, err := e.runner.Run(ctx, execseam.Spec{
		Name:  "pfctl",
		Args:  []string{"-a", anchor, "-f", "-"},
		Stdin: bytes.NewBufferString(rules),
	}); err != nil {
		return contracts.NewError(contracts.ErrNetworkSetup, "pfctl load failed for "+anchor, err)
	}
	return nil
}
```

- [ ] **Step 4: Run full verify gate**

Run: `./scripts/verify.sh full`
Expected: PASS

- [ ] **Step 5: Commit Track C**

```bash
git add pkg/netbsd
git commit -m "feat(netbsd): add FreeBSD pf anchor compiler, k3lo0 VIP sync, and NetworkBackend"
```
