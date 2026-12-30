# `k3freebsd` Master Architecture, Milestone Gate & Frozen Cross-Track Contracts

> **For agentic workers:** REQUIRED SUB-SKILL: Use `superpowers:subagent-driven-development` (or `cvm` parallel Docker sandboxes) after completing **Wave 0 (`Task 0.1`)** below. Wave 1 (**Tracks A, B, C, D**) and Wave 2 (**Tracks E1, E2, E3**) have strictly disjoint file ownership and execute concurrently.

**Goal:** Build `k3freebsd`, a single-binary Kubernetes distribution for FreeBSD 14.3/15.x that supervises an unmodified upstream Kubernetes control plane over `kine` (pure-Go SQLite WAL) and schedules native FreeBSD VNET jails (`ocijail` + ZFS + `rctl` + `pf`), Linuxulator pods, and `bhyve` micro-VMs with 100% `kubectl`, Helm, and `k9s` compatibility.

**Architecture:** Reuses `k3sm-io`'s proven non-forking split (`Supervised` upstream `kube-apiserver`/`kube-scheduler`/`kube-controller-manager` + `kine` + `virtual-kubelet` `v1.14.1` + WireGuard `MeshPeer` CRD) while replacing all macOS/Darwin workarounds (`Seatbelt`, `APFS`, `lo0` `/32` proxy, `DYLD` DNS shim, `Virtualization.framework`) with native FreeBSD primitives (`ocijail`, ZFS CoW `refquota` datasets, `rctl(8)`, VNET `epair` + `if_bridge`, `pf(4)` anchors + `k3lo0` loopback translation, in-kernel `if_wg(4)`, Linuxulator, and `bhyve`).

**Tech Stack:** Go `1.26.0` (`CGO_ENABLED=0`, cross-compiled `GOOS=freebsd GOARCH=amd64|arm64`), Kubernetes `v1.36+`/`v1.37` control-plane binaries, `k3s-io/kine` (`modernc.org/sqlite`), `virtual-kubelet v1.14.1`, `google/go-containerregistry`, `golang.zx2c4.com/wireguard/wgctrl` (`wgfreebsd` `SIOCSWG`), `sysutils/ocijail` (`v0.6.1+`/`0.7.0`), FreeBSD base `zfs(8)`, `rctl(8)`, `pfctl(8)`, `ifconfig(8)`, `wg(8)`, `bhyve(8)`.

---

## 0. Farm, VM & MCP Execution Infrastructure (`monster` + `om1` + `bigmac`)

Verified via `tool-registry.py`, `ai-dev-build --json doctor` / `inventory` (3 verified hosts, 15 VMs, 290 tools), `build-tooling`, and `monster` MCP servers:

| Host / MCP Surface | Role in Parallel `k3freebsd` Build & Test | Provisioned FreeBSD VMs & Tooling |
| :--- | :--- | :--- |
| **`monster`** (`linux/x86_64`, 32 CPUs, ~81 GiB free RAM — local coordinator) | Runs parallel `cvm` Docker coding sandboxes (Tracks A–D, E1–E3), cross-compiles `freebsd/{amd64,arm64}`, and hosts **2 independent local FreeBSD 15.1 KVM VMs** for parallel kernel subsystem & 2-node cluster tests. | • `freebsd-dev` (`qemu:///session` via `~/src/infra/prov-vms/prov-vm`, 8 vCPU / 16 GiB, nested AMD-V `svm=1`)<br>• `bsd1` (`qemu:///session` via `virsh`, 8 vCPU / 16 GiB, nested `svm=1`)<br>• Standalone images/launchers: `~/src/vms/scripts` (`freebsd-kvm`), `~/src/infra/win-devvm/bsd-vm.sh` |
| **`om1`** (`linux/x86_64`, 24 CPUs, ~52 GiB free RAM — remote farm host via `monster`) | Independent FreeBSD VM runner for **parallel kernel testing** (unblocking `monster`), clean-room `M1` install/torture runs, and **cross-physical-host** `if_wg(4)` WireGuard `MeshPeer` E2E (`monster:freebsd-dev` <-> `om1:freebsd-dev`). | • `freebsd-dev` (`qemu:///session` on `om1`)<br>• Verified tools on `om1`: `cvm`, `virsh`, `qemu-system-x86_64`, `go`, `docker`, `podman` |
| **`bigmac`** (`macos/arm64` — remote farm host via `monster`) | Optional `freebsd/arm64` verification target (`win-devvm/bsd-vm.sh` runs native CPU-arch QEMU guests via `qemu-system-aarch64`). | • `qemu-system-aarch64`, `go`, `podman`, `tart` |
| **MCP Servers & Farm CLIs on `monster`** | • **`cvm` MCP** (`cvm_run_task`, `cvm_create_sandbox`, `cvm_exec`, `cvm_list_sandboxes`) — primary sandboxed subagent runner for parallel Tracks A–D & E1–E3.<br>• **`cvm-fleet` MCP** (`list_vms`, `spinup_vm`, `start_vm`, `stop_vm`, `snapshot_vm`, `restore_vm`, `run_task` when `cvmd` is active).<br>• **`ai-dev-build` / `build-relay` / `build-tooling`** (`~/src/tools/*`, `~/.local/bin/*`) — farm inventory, target planning, and `scheduler observe-start`/`observe-end` build telemetry.<br>• **`repograph-mcp` / `codegraph` / `ontology-mcp`** — cross-repo symbol & architecture indexing. | Record external VM test runs with `ai-dev-build scheduler observe-start` / `observe-end`; never start VMs or alter host policy without explicit execution approval. |

---

## 1. First Major Milestone Decision: **Working Alpha (`M1`)** vs **MVP (`M2`)**

**Recommendation:** Mark **`M1: Working Alpha` (Single-Node Turnkey Native FreeBSD Cluster + 100% `k9s` Green)** as the **First Major Milestone**, followed immediately by **`M2: Multi-Node & Multi-Runtime MVP`**.

### Why `M1: Working Alpha` Is the Correct First Gate
1. **Retires 80% of kernel integration risk in ~40% of total effort:** Proves `kine` + `Supervised` K8s control plane, `ocijail` VNET + ZFS/UFS CoW + `rctl`, `pf` `k3lo0` ClusterIP/hairpin NAT, and `virtual-kubelet` SPDY/WebSocket streaming (`exec`, `logs`, `port-forward`, `/stats/summary`) end-to-end on our local `freebsd-dev` (FreeBSD 15.1-RELEASE) KVM VM before adding multi-node mesh or hypervisor variables.
2. **Delivers an immediately usable product:** A single-node `k3freebsd server` already replaces `podman kube play` and `dfr/kubernetes-demo` for single-host FreeBSD ZFS servers, edge appliances, and developer workstations with full `k9s` observability.
3. **Unlocks clean Wave-2 parallelism:** Once `M1` is green on `freebsd-dev`, WireGuard multi-node mesh (`freebsd-dev` + `bsd1`), `pf` `NetworkPolicy` + Helm/`rc.d`, and `Linuxulator`/`bhyve` `RuntimeClass` tracks proceed in parallel against a stable single-node baseline.

| Dimension | ★ **M1: Working Alpha (FIRST MAJOR MILESTONE)** | **M2: Multi-Node & Multi-Runtime MVP** |
| :--- | :--- | :--- |
| **Topology** | Single-node `k3freebsd server` (`freebsd-dev`, FreeBSD 15.1) | Multi-node `server` + `agent` (`freebsd-dev` + `bsd1`, 2+ nodes) |
| **Control Plane & State** | `kine` (SQLite WAL, `CGO_ENABLED=0`) + supervised `apiserver`, `scheduler`, `controller-manager` + in-process `kube-dns` + `metrics-server` | + `k3freebsd agent --server --token` join bootstrap, node certificate rotation, `/usr/local/etc/rc.d/k3freebsd` service installer |
| **Workloads (`RuntimeClass`)** | `freebsd` (default native FreeBSD VNET jail via `ocijail`) | + `linux` (`Linuxulator` `linux64.ko` VNET jail) + `vm` (`bhyve` UEFI UKI Linux micro-VM via `virtio-console` HTTP/2 gRPC `guest/v1`) |
| **Storage** | ZFS ChainID CoW layers (`@ro` + `zfs clone` + `refquota`), auto file-zpool or UFS fallback on UFS hosts, `nullfs -o ro` ConfigMap/Secret, `k3freebsd.io/zfs-local` dynamic PVC | + ZFS volume snapshot/restore CLI (`k3freebsd snapshot`) & image GC (`PruneImages`) |
| **Networking** | VNET `k3fbsd0` bridge + `epair`, `pf` egress SNAT, `ClusterIP` (`k3lo0` host+pod DNAT), `NodePort`, hairpin NAT | + In-kernel `if_wg(4)` (`k3wg0`) encrypted pod mesh (`MeshPeer` CRD) + per-pod `pf` `NetworkPolicy` (`in/out on epairXa`) + `HelmChart` CRD controller |
| **Machine-Verifiable Exit Gate** | `k3freebsd server` Ready in `<15s`; FreeBSD pod w/ ZFS PVC + ConfigMap reaches `Running`; Pod->ClusterIP, Host->ClusterIP (`metrics-server`), Hairpin, and NodePort pass; `kubectl top nodes/pods`, `logs -f`, `exec -it` (TTY resize), `port-forward`, and **`k9s` live session** all pass with zero leaked jails/epairs/mounts on teardown. | 2-node cluster (`freebsd-dev` + `bsd1`) passes cross-node pod-to-pod & ClusterIP over `if_wg`; `NetworkPolicy` default-deny/allow passes; `RuntimeClass: freebsd`, `linux`, and `vm` pods run concurrently and communicate over the same Service VIP; `HelmChart` deploys a multi-pod release cleanly. |

---

## 2. Ground-Truth Research Findings & Key Architectural Decisions (ADRs)

Our parallel code/kernel audits of `k3sm-io/*`, `dfr/ocijail` (`0.7.0-dev`), FreeBSD `releng/14.3` & `15.1` kernel sources, and the local KVM fleet surfaced **six non-obvious constraints** baked directly into these plans:

1. **ADR-01 — `k3lo0` Cloned Loopback for Host-to-`ClusterIP` `pf` Translation (`sys/netpfil/pf/pf_lb.c`):**
   - *Finding:* FreeBSD `pf_get_translation()` evaluates `PF_RULESET_RDR` **only on `PF_IN`**, never on `PF_OUT`. Host-originated connections (e.g., `kube-apiserver` scraping `metrics-server` via its `10.43.x.x` `ClusterIP`) leave via `PF_OUT` and silently bypass `rdr`. Furthermore, most FreeBSD hosts set `set skip on lo0` in `/etc/pf.conf`.
   - *Decision:* Track C creates a dedicated loopback clone `ifconfig lo create name k3lo0` (unaffected by `set skip on lo0`), sets `net.pf.filter_local=1`, and binds active `ClusterIP/32` aliases onto `k3lo0` so host-originated `ClusterIP` packets enter `ip_input()` (`PF_IN` on `k3lo0`), match `rdr`, and rewrite source via `nat` cleanly.
2. **ADR-02 — `rdr` Without `pass` + `pfil_member=1` for `NetworkPolicy` Compatibility:**
   - *Finding:* `rdr pass` sets `PF_PASS` during translation and bypasses all `pf` filter anchors, rendering `NetworkPolicy` impossible on `ClusterIP`/`NodePort` traffic.
   - *Decision:* Track C emits pure `rdr` rules inside `rdr-anchor "k3freebsd/*"` paired with explicit `pass` rules in `anchor "k3freebsd/*"`. With `net.link.bridge.pfil_member=1` and `net.link.bridge.pfil_bridge=0`, Track E2 enforces pod egress via `in on epairXa` and pod ingress via `out on epairXa` (post-`rdr` pod IP).
3. **ADR-03 — `ocijail` Annotations, Hook JID Extraction & Panic-Safe VNET Teardown:**
   - *Finding:* `ocijail` ignores OCI 1.3 top-level `"freebsd"` objects and parses `"annotations"` (`org.freebsd.jail.vnet: "new"`, `org.freebsd.jail.allow.*`). It does not attach VNET interfaces, `kill --all` is a no-op in `0.7.0-dev`, and destroying a jail while active sockets/clones hold VNET `ifnet` refs risks FreeBSD VNET leaks/panics.
   - *Decision:* Track B generates `org.freebsd.jail.vnet: "new"` + registers `k3freebsd hook net-setup` as an OCI `createRuntime` hook (reading `org.freebsd.jail.jid` from `stdin` `state.json`). Teardown strictly runs: (1) kill all jailed PIDs (`jail_remove`/signal sweep), (2) destroy host `epairXa` (`ifconfig veth_<short> destroy`), (3) `ocijail delete --force <id>`, (4) flush pod `pf` sub-anchor, (5) `rctl -r jail:<id>:`, (6) unmount & destroy ZFS container clone.
4. **ADR-04 — ZFS ChainID Datasets, `refquota`, and UFS-Host Auto-Bootstrap (`freebsd-dev` / `bsd1`):**
   - *Finding:* Local `freebsd-dev` and `bsd1` VMs run `FreeBSD 15.1-RELEASE` on **UFS** (`BASIC-CLOUDINIT-ufs`). Also, keying stacked OCI layers by raw `diff_id` collides when two images share a layer digest above different parent chains; and `rctl -u` lacks cumulative `readbytes`/`writebytes`.
   - *Decision:* Track B keys ZFS layer datasets by OCI **`ChainID`** (`sha256(parentChainID + " " + diffID)`), enforces `ephemeral-storage` and PVC limits with ZFS `refquota` (not `quota`), reports container storage usage via `zfs get -Hp -o value referenced,used`, and auto-bootstraps a sparse file-backed ZFS pool (`/var/db/k3freebsd/zpool.img`, configurable `--zfs-pool` or `--storage-driver=ufs` fallback) when no existing host zpool is detected.
5. **ADR-05 — Pure-Go Cross-Compile & Decoupled Subsystems (Avoiding `k3sm`'s Transitive Darwin Lock-In):**
   - *Finding:* `k3sm` compiles cleanly in ~85% of packages, except `cmd/k3sm` imports `runtimed` (`Code-Hex/vz`) and `darwin-net` (`LOCAL_PEERCRED`, Darwin `if_msghdr`) directly. Meanwhile `kine` (`modernc.org/sqlite`), `virtual-kubelet v1.14.1`, `coredns`, and `metrics-server` compile cleanly with `GOOS=freebsd GOARCH=amd64 CGO_ENABLED=0`.
   - *Decision:* Every OS interaction in `k3freebsd` goes through `pkg/execseam.Runner` (allowing 100% deterministic unit & contract tests on Linux hosts without root, plus `GOOS=freebsd GOARCH=amd64 CGO_ENABLED=0 go build ./...` compile verification on every commit).
6. **ADR-06 — `bhyve` UEFI UKI + `virtio-console` HTTP/2 gRPC (`virtio-vsock` Absence):**
   - *Finding:* FreeBSD `bhyve` has **no `virtio-vsock`** in 14.3 or 15.x, and `bhyveload` boots FreeBSD guests only. `virtio-console` exposes a host Unix socket mapped to `/dev/vport0p1` in Linux (1 host connection per port).
   - *Decision:* Track E3 boots minimal Linux micro-VMs via `BHYVE_UEFI.fd` + EFI-stub Unified Kernel Image (`\EFI\BOOT\BOOTX64.EFI`) and runs `k3sm.guest.v1.GuestAgent` gRPC (HTTP/2 multiplexes unlimited concurrent `Exec`/`Logs`/`Stats` streams over the single persistent `virtio-console` Unix domain socket connection!).

---

## 3. System Architecture & Parallel Execution DAG

### 3.1 Runtime Architecture (`k3freebsd`)

```mermaid
flowchart TD
    CLI["k3freebsd CLI & Daemon (server / agent / status / doctor)"]
    KINE["kine (Pure-Go SQLite WAL :2379)"]
    CP["Supervised Upstream K8s Control Plane<br/>kube-apiserver (:6444) · scheduler · controller-manager"]
    DNS["In-Process Cluster DNS (kube-dns :53)"]
    VK["Track D: Virtual-Kubelet Provider + HTTPS Stream Server (:10250)<br/>/containerLogs · /exec · /attach · /portForward · /stats/summary"]
    PVC["Track D: Local ZFS PVC Provisioner (k3freebsd.io/zfs-local)"]
    RT["Track B: Runtime Engine<br/>OCI Puller · ZFS ChainID Snapshotter · ocijail Driver · rctl Stats"]
    NET["Track C: FreeBSD Network Engine<br/>IPAM · k3fbsd0 Bridge + VNET epair · k3lo0 + pfctl EndpointSlice Proxy"]
    WG["Track E1 (M2): if_wg (k3wg0) MeshPeer Controller"]
    NP["Track E2 (M2): pf NetworkPolicy + HelmChart + rc.d"]
    MR["Track E3 (M2): Linuxulator + bhyve UEFI/virtio-console VM Backend"]
    K9S["k9s / kubectl / Helm Client"]

    K9S <-->|"K8s API + SPDY/WS"| CP
    CLI --> KINE --> CP
    CLI --> DNS
    CLI --> VK
    CLI --> PVC
    CP <-->|"TLS /10250"| VK
    VK -->|"contracts.RuntimeBackend"| RT
    VK -->|"contracts.NetworkBackend"| NET
    PVC -->|"contracts.VolumeManager"| RT
    CP -->|"Endpoints / Services"| NET
    CP -->|"MeshPeer CRD"| WG --> NET
    CP -->|"NetworkPolicy / HelmChart"| NP --> NET
    RT -->|"RuntimeClass: linux / vm"| MR
```

### 3.2 Parallel Execution Waves & Dependency DAG

```mermaid
flowchart LR
    W0["Wave 0: Foundation (~15 min)<br/>go.mod + pkg/contracts + pkg/execseam + scripts/verify.sh"]

    subgraph Wave1["Wave 1: 4 Concurrent Zero-Overlap Tracks"]
        TA["Track A: Control Plane, PKI, kine, DNS & CLI<br/>(cmd/k3freebsd, pkg/certs, pkg/executor, pkg/dns, pkg/addons)"]
        TB["Track B: OCI Pull, ZFS/UFS CoW, ocijail & rctl<br/>(pkg/oci, pkg/storage, pkg/rctl, pkg/ocijail, pkg/runtime)"]
        TC["Track C: IPAM, VNET epair, k3lo0 & pf Proxy<br/>(pkg/netbsd/ipam, pkg/netbsd/vnet, pkg/netbsd/pf, pkg/netbsd/proxy)"]
        TD["Track D: VKProvider, SPDY/WS Streams, ZFS PVC & E2E<br/>(pkg/vk, pkg/provisioner, e2e/alpha)"]
    end

    M1{{"★ FIRST MAJOR MILESTONE<br/>M1: Working Alpha Gate<br/>(freebsd-dev FreeBSD 15.1 + k9s)"}}

    subgraph Wave2["Wave 2: 3 Concurrent Zero-Overlap Tracks"]
        TE1["Track E1: Agent Join + if_wg MeshPeer<br/>(pkg/mesh, pkg/agent, e2e/mesh)"]
        TE2["Track E2: pf NetworkPolicy + HelmChart + rc.d<br/>(pkg/netbsd/netpol, pkg/helm, pkg/rcd)"]
        TE3["Track E3: Linuxulator + bhyve Micro-VM RuntimeClass<br/>(pkg/runtime/linuxulator, pkg/runtime/bhyve, guest-init)"]
    end

    M2{{"M2: Multi-Node & Multi-Runtime MVP<br/>(freebsd-dev + bsd1 2-Node Cluster)"}}

    W0 --> TA & TB & TC & TD
    TA & TB & TC & TD --> M1
    M1 --> TE1 & TE2 & TE3
    TE1 & TE2 & TE3 --> M2
```

---

## 4. Disjoint File Ownership Matrix (Zero Merge Conflicts)

No two parallel tracks within the same wave modify the same directory or file:

| Wave / Track | Plan Document | Exclusive Owned Paths | Allowed Read-Only Imports |
| :--- | :--- | :--- | :--- |
| **Wave 0** | `00-MASTER-ARCHITECTURE-AND-CONTRACTS.md` | `go.mod`, `go.sum`, `Makefile`, `scripts/verify.sh`, `pkg/contracts/**`, `pkg/execseam/**` | Go stdlib |
| **Wave 1 — Track A** | `01-TRACK-A-CONTROL-PLANE-AND-CLI.md` | `cmd/k3freebsd/**`, `pkg/config/**`, `pkg/certs/**`, `pkg/executor/**`, `pkg/dns/**`, `pkg/addons/**`, `pkg/doctor/**` | `pkg/contracts`, `pkg/execseam` |
| **Wave 1 — Track B** | `02-TRACK-B-RUNTIME-OCIJAIL-ZFS-RCTL.md` | `pkg/oci/**`, `pkg/storage/**`, `pkg/rctl/**`, `pkg/ocijail/**`, `pkg/runtime/**` *(excluding `linuxulator/`, `bhyve/`)* | `pkg/contracts`, `pkg/execseam` |
| **Wave 1 — Track C** | `03-TRACK-C-FREEBSD-NET-VNET-PF.md` | `pkg/netbsd/ipam/**`, `pkg/netbsd/sysctl/**`, `pkg/netbsd/vnet/**`, `pkg/netbsd/pf/**`, `pkg/netbsd/proxy/**`, `pkg/netbsd/engine.go`, `pkg/netbsd/engine_test.go` | `pkg/contracts`, `pkg/execseam` |
| **Wave 1 — Track D** | `04-TRACK-D-VKPROVIDER-STREAMING-AND-ALPHA-HARNESS.md` | `pkg/vk/**`, `pkg/provisioner/**`, `pkg/wiring/**`, `e2e/alpha/**`, `scripts/vm-alpha-e2e.sh` | `pkg/contracts`, `pkg/execseam` |
| **Wave 2 — Track E1** | `05-TRACK-E-MVP-MESH-NETPOL-MULTI-RUNTIME.md` | `pkg/apis/netv1/**`, `pkg/mesh/**`, `pkg/agent/**`, `e2e/mesh/**` | `pkg/contracts`, `pkg/execseam`, `pkg/certs` |
| **Wave 2 — Track E2** | `05-TRACK-E-MVP-MESH-NETPOL-MULTI-RUNTIME.md` | `pkg/netbsd/netpol/**`, `pkg/apis/helmv1/**`, `pkg/helm/**`, `pkg/rcd/**` | `pkg/contracts`, `pkg/execseam`, `pkg/netbsd/pf` |
| **Wave 2 — Track E3** | `05-TRACK-E-MVP-MESH-NETPOL-MULTI-RUNTIME.md` | `pkg/runtime/linuxulator/**`, `pkg/runtime/bhyve/**`, `cmd/k3freebsd-guest-agent/**` | `pkg/contracts`, `pkg/execseam`, `pkg/ocijail` |

> **Integration Rule (`pkg/wiring/`):** During Wave 1, `cmd/k3freebsd` depends only on `contracts.NodeStackFactory` (a single function pointer registered or passed in). Track D owns `pkg/wiring/` (or final M1 wiring commit after Tracks A–D merge) to bind `runtime.New()`, `netbsd.New()`, `vk.New()`, and `provisioner.New()` together.

---

## 5. Global Constraints

Every task across every plan implicitly includes all rules below:

1. **Go & Cross-Compile Gate:** Go `1.26.0`, `CGO_ENABLED=0`. Every commit MUST compile cleanly for **both** `GOOS=linux GOARCH=amd64` (for fast host unit/contract tests) and `GOOS=freebsd GOARCH=amd64` + `GOOS=freebsd GOARCH=arm64`.
2. **OS Seam Mandate (`pkg/execseam`):** No package outside `pkg/execseam` may call `os/exec.Command` directly for FreeBSD kernel utilities (`ocijail`, `zfs`, `zpool`, `rctl`, `ifconfig`, `jexec`, `jail`, `route`, `pfctl`, `kldload`, `kldstat`, `sysctl`, `mount_nullfs`, `umount`, `wg`, `bhyve`). All invocations MUST route through `execseam.Runner` so deterministic fake runners test exact command sequences, retries, and rollback on Linux without privileges.
3. **Host `pf.conf` Non-Clobber Invariant:** Never overwrite `/etc/pf.conf` rules; only verify/append `k3freebsd/*` anchor delegation lines if missing (idempotently between `# BEGIN k3freebsd` / `# END k3freebsd` markers) and program all translations/filters strictly inside `k3freebsd/*` sub-anchors via `pfctl -a "k3freebsd/<subanchor>" -f -`.
4. **Cluster CIDR Defaults (matching `k3sm` conventions):**
   - Pod Cluster CIDR: `10.42.0.0/16` (Default single-node Pod CIDR: `10.42.0.0/24`, Bridge `k3fbsd0` GW: `10.42.0.1/24`).
   - Service ClusterIP CIDR: `10.43.0.0/16` (`kubernetes.default` VIP: `10.43.0.1`, `kube-dns` VIP: `10.43.0.10`).
   - API Server Port: `6444` (`127.0.0.1` or `--bind-address`), `kine` Port: `2379` (`127.0.0.1`), Virtual-Kubelet HTTPS Port: `10250`.
   - Default Data Root: `/var/db/k3freebsd`, Default Runtime State Root: `/var/run/k3freebsd`.
5. **Typed Errors:** All contract failures return `contracts.CodedError` carrying a machine-checkable `contracts.ErrorCode` (never untyped string errors across subsystem boundaries).
6. **Zero Resource Leaks on Teardown:** Deleting a pod MUST leave zero residual `ocijail` state directories, zero `jls -v` jails, zero `epair` interfaces, zero `nullfs`/`devfs`/`tmpfs` mounts, zero `rctl` rules, zero `pf` pod sub-anchors, and zero ZFS container clone datasets.
7. **Local CI Conservation:** Run `scripts/verify.sh` locally (and FreeBSD VM E2E against `freebsd-dev` / `bsd1` via `prov-vm`) — zero hosted GitHub Actions CI burns during development.

---

## 6. Frozen Cross-Track Contracts (`pkg/contracts` & `pkg/execseam`)

### Wave 0 — Task 0.1: Bootstrap Repository, `pkg/execseam`, `pkg/contracts`, and `scripts/verify.sh`

**Files:**
- Create: `go.mod`
- Create: `pkg/execseam/runner.go`
- Create: `pkg/execseam/runner_test.go`
- Create: `pkg/contracts/contracts.go`
- Create: `pkg/contracts/contracts_test.go`
- Create: `scripts/verify.sh`

- [ ] **Step 1: Initialize git repo (if not initialized) and write `go.mod`**

```go
// go.mod
module github.com/bsommers/k3freebsd

go 1.26.0
```

- [ ] **Step 2: Write failing tests for `pkg/execseam` and `pkg/contracts`**

```go
// pkg/execseam/runner_test.go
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
```

```go
// pkg/contracts/contracts_test.go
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
```

- [ ] **Step 3: Run tests to verify RED**

Run: `go test ./pkg/... -v`
Expected: FAIL (`cannot find package` / undefined symbols).

- [ ] **Step 4: Implement `pkg/execseam/runner.go`, `pkg/contracts/contracts.go`, and `scripts/verify.sh`**

```go
// pkg/execseam/runner.go
package execseam

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
)

var ErrUnexpectedCommand = errors.New("execseam: unexpected command")

type Spec struct {
	Name  string
	Args  []string
	Env   []string
	Dir   string
	Stdin io.Reader
}

type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

type RecordedCall struct {
	Name  string
	Args  []string
	Stdin string
}

type Runner interface {
	Run(ctx context.Context, spec Spec) (Result, error)
}

type OSRunner struct{}

func NewOSRunner() *OSRunner { return &OSRunner{} }

func (r *OSRunner) Run(ctx context.Context, spec Spec) (Result, error) {
	cmd := exec.CommandContext(ctx, spec.Name, spec.Args...)
	if len(spec.Env) > 0 {
		cmd.Env = spec.Env
	}
	cmd.Dir = spec.Dir
	cmd.Stdin = spec.Stdin
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	return Result{
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		ExitCode: code,
	}, err
}

type HandlerFunc func(ctx context.Context, call RecordedCall) (Result, error)

type FakeRunner struct {
	mu       sync.Mutex
	exact    map[string]HandlerFunc
	fallback HandlerFunc
	calls    []RecordedCall
}

func NewFakeRunner() *FakeRunner {
	return &FakeRunner{exact: make(map[string]HandlerFunc)}
}

func keyOf(name string, args []string) string {
	return name + "\x00" + strings.Join(args, "\x00")
}

func (f *FakeRunner) On(name string, args []string, res Result) {
	f.OnFunc(name, args, func(_ context.Context, _ RecordedCall) (Result, error) {
		if res.ExitCode != 0 {
			return res, fmt.Errorf("%s exited with %d: %s", name, res.ExitCode, res.Stderr)
		}
		return res, nil
	})
}

func (f *FakeRunner) OnFunc(name string, args []string, fn HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exact[keyOf(name, args)] = fn
}

func (f *FakeRunner) SetFallback(fn HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fallback = fn
}

func (f *FakeRunner) Calls() []RecordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]RecordedCall, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *FakeRunner) Run(ctx context.Context, spec Spec) (Result, error) {
	var stdinStr string
	if spec.Stdin != nil {
		b, _ := io.ReadAll(spec.Stdin)
		stdinStr = string(b)
	}
	call := RecordedCall{
		Name:  spec.Name,
		Args:  append([]string(nil), spec.Args...),
		Stdin: stdinStr,
	}
	f.mu.Lock()
	f.calls = append(f.calls, call)
	fn, ok := f.exact[keyOf(spec.Name, spec.Args)]
	fb := f.fallback
	f.mu.Unlock()

	if ok {
		return fn(ctx, call)
	}
	if fb != nil {
		return fb(ctx, call)
	}
	return Result{ExitCode: 127}, fmt.Errorf("%w: %s %s", ErrUnexpectedCommand, spec.Name, strings.Join(spec.Args, " "))
}
```

```go
// pkg/contracts/contracts.go
package contracts

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"time"
)

type ErrorCode string

const (
	ErrInvalidSpec       ErrorCode = "INVALID_SPEC"
	ErrNotFound          ErrorCode = "NOT_FOUND"
	ErrAlreadyExists     ErrorCode = "ALREADY_EXISTS"
	ErrImagePull         ErrorCode = "IMAGE_PULL"
	ErrPlatformMismatch  ErrorCode = "PLATFORM_MISMATCH"
	ErrStorageSetup      ErrorCode = "STORAGE_SETUP"
	ErrNetworkSetup      ErrorCode = "NETWORK_SETUP"
	ErrSandboxSpawn      ErrorCode = "SANDBOX_SPAWN"
	ErrResourceExhausted ErrorCode = "RESOURCE_EXHAUSTED"
	ErrPrerequisite      ErrorCode = "PREREQUISITE_MISSING"
	ErrUnsupported       ErrorCode = "UNSUPPORTED"
	ErrInternal          ErrorCode = "INTERNAL"
)

type CodedError struct {
	Code    ErrorCode
	Message string
	Cause   error
}

func NewError(code ErrorCode, msg string, cause error) *CodedError {
	return &CodedError{Code: code, Message: msg, Cause: cause}
}

func (e *CodedError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Code, e.Message, e.Cause)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

func (e *CodedError) Unwrap() error { return e.Cause }

func HasCode(err error, code ErrorCode) bool {
	var ce *CodedError
	return errors.As(err, &ce) && ce.Code == code
}

type RuntimeClassName string

const (
	RuntimeClassFreeBSD RuntimeClassName = "freebsd"
	RuntimeClassLinux   RuntimeClassName = "linux"
	RuntimeClassVM      RuntimeClassName = "vm"
)

type PodPhase string

const (
	PodPending   PodPhase = "Pending"
	PodRunning   PodPhase = "Running"
	PodSucceeded PodPhase = "Succeeded"
	PodFailed    PodPhase = "Failed"
)

type VolumeKind string

const (
	VolumeEmptyDir  VolumeKind = "EmptyDir"
	VolumeHostDirectory VolumeKind = "HostPath"
	VolumeProjectedRO   VolumeKind = "ProjectedReadOnly" // ConfigMap, Secret, DownwardAPI, Projected
	VolumeZFSLocalPVC   VolumeKind = "ZFSLocalPVC"
)

type VolumeSpec struct {
	Name           string
	Kind           VolumeKind
	HostSourcePath string            // Populated for HostPath, ZFSLocalPVC, or pre-materialized ProjectedRO
	Files          map[string][]byte // Relative file path -> content for ProjectedReadOnly
	FileModes      map[string]uint32 // Optional file mode overrides (default 0444)
	SizeLimitBytes int64
	ReadOnly       bool
	MemoryBacked   bool // true for Secret / EmptyDir Medium=Memory (tmpfs)
}

type VolumeMountSpec struct {
	Name          string
	MountPath     string
	SubPath       string
	ReadOnly      bool
}

type ResourceLimits struct {
	MilliCPU              int64 // e.g., 1000 = 1 core => rctl pcpu:deny=100
	MemoryBytes           int64 // rctl memoryuse:deny=<bytes>
	EphemeralStorageBytes int64 // zfs refquota=<bytes>
	MaxProcs              int64 // rctl maxproc:deny=<n>
}

type ContainerSpec struct {
	Name            string
	Image           string
	ImagePullPolicy string // Always, IfNotPresent, Never
	Command         []string
	Args            []string
	WorkingDir      string
	Env             map[string]string
	UID             *int64
	GID             *int64
	TTY             bool
	Stdin           bool
	Mounts          []VolumeMountSpec
	Limits          ResourceLimits
}

type RegistryAuth struct {
	Server   string
	Username string
	Password string
	Auth     string
}

type PodSandboxSpec struct {
	PodUID                    string
	Namespace                 string
	Name                      string
	Hostname                  string
	DNSServers                []netip.Addr
	DNSSearch                 []string
	RuntimeClass              RuntimeClassName
	HostNetwork               bool
	TerminationGracePeriodSec int64
	Labels                    map[string]string
	Annotations               map[string]string
	InitContainers            []ContainerSpec
	Containers                []ContainerSpec
	Volumes                   []VolumeSpec
	PullSecrets               []RegistryAuth
	Network                   *PodNetworkAllocation
}

func (s PodSandboxSpec) Validate() error {
	if s.PodUID == "" || s.Namespace == "" || s.Name == "" {
		return NewError(ErrInvalidSpec, "pod_uid, namespace, and name are required", nil)
	}
	if len(s.Containers) == 0 {
		return NewError(ErrInvalidSpec, "at least one container is required", nil)
	}
	for _, c := range s.Containers {
		if c.Name == "" || c.Image == "" {
			return NewError(ErrInvalidSpec, "container name and image are required", nil)
		}
	}
	return nil
}

type ContainerStateKind string

const (
	ContainerWaiting    ContainerStateKind = "Waiting"
	ContainerRunning    ContainerStateKind = "Running"
	ContainerTerminated ContainerStateKind = "Terminated"
)

type ContainerStatus struct {
	Name         string
	ContainerID  string
	Image        string
	ImageDigest  string
	State        ContainerStateKind
	Reason       string
	Message      string
	StartedAt    time.Time
	FinishedAt   time.Time
	ExitCode     int32
	RestartCount int32
	Ready        bool
}

type PodSandboxStatus struct {
	PodUID                string
	Namespace             string
	Name                  string
	Phase                 PodPhase
	PodIP                 netip.Addr
	HostIP                netip.Addr
	StartedAt             time.Time
	Reason                string
	Message               string
	InitContainerStatuses []ContainerStatus
	ContainerStatuses     []ContainerStatus
}

type TerminalSize struct {
	Width  uint16
	Height uint16
}

type ExecOptions struct {
	PodUID    string
	Container string
	Command   []string
	Stdin     io.Reader
	Stdout    io.Writer
	Stderr    io.Writer
	TTY       bool
	Resize    <-chan TerminalSize
}

type LogOptions struct {
	PodUID     string
	Container  string
	Follow     bool
	Previous   bool
	TailLines  int64
	SinceTime  time.Time
	Timestamps bool
}

type ContainerStats struct {
	Name               string
	StartTime          time.Time
	UsageNanoCores     uint64
	UsageCoreNanoSecs  uint64
	WorkingSetBytes    uint64
	RSSBytes           uint64
	RootfsUsedBytes    uint64
	RootfsCapBytes     uint64
	LogsUsedBytes      uint64
}

type PodStats struct {
	PodUID            string
	Namespace         string
	Name              string
	StartTime         time.Time
	Containers        []ContainerStats
	EphemeralUsedByte uint64
	EphemeralCapByte  uint64
	RxBytes           uint64
	TxBytes           uint64
}

type NodeStats struct {
	NodeName          string
	StartTime         time.Time
	UsageNanoCores    uint64
	UsageCoreNanoSecs uint64
	WorkingSetBytes   uint64
	AvailableMemBytes uint64
	FsAvailableBytes  uint64
	FsCapacityBytes   uint64
	FsUsedBytes       uint64
	Pods              []PodStats
}

// RuntimeBackend is implemented by Track B (and extended in Track E3 for linux/vm RuntimeClasses)
// and consumed by Track D (VKProvider).
type RuntimeBackend interface {
	Preflight(ctx context.Context) error
	CreatePod(ctx context.Context, spec PodSandboxSpec) (*PodSandboxStatus, error)
	DeletePod(ctx context.Context, podUID string, gracePeriod time.Duration) error
	GetPodStatus(ctx context.Context, podUID string) (*PodSandboxStatus, error)
	ListPods(ctx context.Context) ([]*PodSandboxStatus, error)
	GetContainerLogs(ctx context.Context, opts LogOptions) (io.ReadCloser, error)
	ExecInContainer(ctx context.Context, opts ExecOptions) (int32, error)
	DialPodPort(ctx context.Context, podUID string, port uint16) (io.ReadWriteCloser, error)
	CollectStats(ctx context.Context) (*NodeStats, error)
}

// VolumeManager is implemented by Track B (ZFS/UFS local storage) and consumed by Track D (PVC controller).
type VolumeManager interface {
	ProvisionPVC(ctx context.Context, pvcUID string, capacityBytes int64) (hostMountPath string, err error)
	DeletePVC(ctx context.Context, pvcUID string) error
}

type PodNetworkAllocation struct {
	PodUID       string
	PodIP        netip.Addr
	PodPrefix    netip.Prefix
	GatewayIP    netip.Addr
	BridgeName   string
	HostIfName   string // e.g. veth_a1b2c3d4
	JailIfName   string // eth0
	MTU          int
}

type ServicePortRule struct {
	Name       string
	Protocol   string // "tcp" or "udp"
	ClusterIP  netip.Addr
	Port       uint16
	TargetPort uint16
	NodePort   uint16 // 0 if none
	Endpoints  []netip.Addr
	Sticky     bool // SessionAffinity: ClientIP
}

type MeshPeerSpec struct {
	NodeName            string
	PublicKey           string
	Endpoint            string // host:port
	WireGuardIP         netip.Addr
	PodCIDR             netip.Prefix
	PersistentKeepalive int
}

// NetworkBackend is implemented by Track C (and extended in Track E1/E2) and consumed by Track B/D/A.
type NetworkBackend interface {
	Preflight(ctx context.Context) error
	SetupPodNetwork(ctx context.Context, podUID string, jailIDOrName string) (*PodNetworkAllocation, error)
	TeardownPodNetwork(ctx context.Context, podUID string) error
	ReconcileServices(ctx context.Context, rules []ServicePortRule) error
}

// CheckResult is emitted by `k3freebsd doctor` health checks across all tracks.
type CheckResult struct {
	Name        string
	Passed      bool
	Detail      string
	Remediation string
}
```

```bash
#!/usr/bin/env bash
# scripts/verify.sh — Layered local verification gate for k3freebsd
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

TIER="${1:-quick}" # quick | unit | cross | full

echo "==> [1/3] Vet & Format Check"
UNFMT="$(gofmt -l .)"
if [[ -n "$UNFMT" ]]; then
  echo "ERROR: unformatted Go files:"
  echo "$UNFMT"
  exit 1
fi
go vet ./...

echo "==> [2/3] Cross-OS Compile Gate (freebsd/amd64, freebsd/arm64, linux/amd64)"
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=freebsd GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...

echo "==> [3/3] Host Unit & Contract Suite (-race)"
if [[ "$TIER" == "quick" || "$TIER" == "unit" ]]; then
  go test -race -count=1 ./pkg/...
elif [[ "$TIER" == "full" ]]; then
  go test -race -count=1 -coverprofile=coverage.out ./...
  go tool cover -func=coverage.out | tail -n 1
fi

echo "PASS: verify.sh ($TIER)"
```

- [ ] **Step 5: Make `scripts/verify.sh` executable, run gate, and commit Wave 0**

```bash
chmod +x scripts/verify.sh
./scripts/verify.sh full
git add go.mod pkg/execseam pkg/contracts scripts/verify.sh
git commit -m "feat(contracts): initialize frozen cross-track contracts, execseam, and verify gate"
```

---

## 7. Master Pre-Build Exhaustive Test Matrix

Every parallel track maps its failing-first tests into the six dimensions below and wires them into `scripts/verify.sh` (host `unit`/`integration`) and `scripts/vm-alpha-e2e.sh` (`system`/`torture`/`security` on `freebsd-dev`):

| Dimension | Track A (Control Plane / DNS / CLI) | Track B (OCI / ZFS / `ocijail` / `rctl`) | Track C (IPAM / VNET / `k3lo0` / `pf`) | Track D (VK / SPDY-WS / PVC / `k9s`) | Suite Tier |
| :--- | :--- | :--- | :--- | :--- | :--- |
| **1. Happy Path & Contract Invariants** | PKI chain valid; `kine` + K8s flags & ordered start/stop; DNS resolves `<svc>.<ns>.svc.cluster.local` `A`/`SRV`/`PTR` | OCI pull & ZFS ChainID `@ro` unpack + `zfs clone`; `ocijail` `config.json` w/ `org.freebsd.jail.vnet="new"`; `rctl` apply & `-u` parse | Node `/24` IPAM alloc/release; `k3fbsd0` + `epair` + VNET route setup; `k3lo0` `/32` alias + `pf` `rdr`/hairpin/SNAT rule render | `VKProvider` pod lifecycle (`Pending`->`Running`->`Succeeded`); `logs`, `exec`, `port-forward`, `/stats/summary`; dynamic ZFS PVC bind | `unit`, `integration`, `system` |
| **2. Boundary & Equivalence Partitions** | Empty search path, `ndots:5` queries, wildcard headless pods, custom ports | `0` CPU/RAM limits (BestEffort), `1m` CPU floor (`pcpu=1`), multi-layer whiteouts (`.wh..wh..opq`), 104-byte Unix console socket path | First/last usable IP in `/24` (skip `.0` network, `.1` gw, `.255` bcast); `0` endpoints Service (`rdr` removed, table flushed); >64-char Service name anchor hash | `tailLines=0`, `tailLines=1`, `0`-byte stdin `exec`, `TIOCSWINSZ` resize storms, empty stats pod list | `unit` |
| **3. Negative, Malformed & Adversarial** | Expired/corrupt cert auto-regeneration check; unknown DNS query `NXDOMAIN`; bad token rejected (`401`) | Path traversal `../../etc/passwd` in OCI tar layer & `VolumeSpec.Files` rejected (`ErrInvalidSpec`); missing `freebsd/amd64` manifest (`ErrPlatformMismatch`); `kern.racct.enable=0` (`ErrPrerequisite`) | Corrupt IPAM state file rejected; invalid protocol or `0` port rejected; `pf.conf` missing newline / `set skip on lo0` detected cleanly | Exec into non-existent container (`ErrNotFound`); port-forward to closed port inside VNET returns clean stream reset; duplicate PVC UID idempotent | `unit`, `security` |
| **4. Idempotency, State & Concurrency** | Concurrent `workdirlock` prevents dual `k3freebsd server`; repeated `addons.Reconciler` apply is no-op | Parallel pulls of shared base layers serialize per ChainID without duplicate `zfs create`; `DeletePod` called twice is idempotent | 50 goroutines allocating/freeing IPs simultaneously produce zero duplicate IPs; `ReconcileServices` diff-updates without flushing untouched anchors | Concurrent `WatchPodStatus` + `DeletePod` races (`go test -race`); replayed PVC `Provision` returns existing dataset path | `unit`, `stress` |
| **5. Dependency Failure & Rollback** | `kine` crash triggers supervised shutdown/restart; missing K8s binary returns actionable remediation | `ocijail start` failure rolls back `ocijail delete --force`, `rctl -r`, and `zfs destroy` clone cleanly; UFS host without `zpool` auto-creates sparse file zpool or UFS fallback | `jexec` route failure destroys `epairXa` and releases IPAM lease; `pfctl -nf -` dry-run validation blocks malformed rules before live reload | Runtime `CreatePod` error transitions Pod condition `PodScheduled`/`Failed` with K8s `Event` instead of hanging `Pending` | `integration`, `torture` |
| **6. Operational & `k9s` Regression Ratchets** | Control-plane cold boot to `Ready` `<15s`; idle RSS `<450 MiB` | Zero residual jails (`jls`), mounts (`mount`), `rctl` rules, or ZFS clones after 20 create/delete cycles | Zero residual `epair` interfaces (`ifconfig -g epair`) or `k3lo0` stale aliases after Service/Pod churn | `k9s` compatibility check: `SelfSubjectAccessReview`, `metrics.k8s.io/v1beta1` `NodeMetrics`/`PodMetrics`, `pods/log`, `pods/exec` TTY, `pods/portforward` | `system`, `perf` |

---

## 8. Threat & Failure Model

| Failure / Threat | Impact if Unmitigated | Concrete Mitigation in Plan |
| :--- | :--- | :--- |
| **OCI Tar / ConfigMap Path Traversal** | Malicious layer symlink or `..` writes onto FreeBSD host rootfs during `tar` unpack or `ProjectedRO` staging | Track B uses safe root-clamped tar extractor (`filepath.Localize` + symlink target clamping inside dataset mountpoint) before snapshotting `@ro`. |
| **Pod Escape to Control Sockets** | Pod accesses `/var/run/k3freebsd/*.sock` or host ZFS datasets | VNET jail root is isolated ZFS clone (`enforce_statfs=1`, no `allow.mount`, no host `/var/run` mount); Secrets stage on `tmpfs` (`0400`) mounted via `nullfs -o ro`. |
| **FreeBSD VNET `epair` Teardown Panic / Leak** | Destroying jail with active sockets/clones leaks kernel VNET structures or panics older 14.x kernels | Track B+C enforce strict 6-step quiescent teardown order: kill processes -> destroy host `epairXa` -> `ocijail delete --force` -> flush `pf` sub-anchor -> `rctl -r` -> destroy ZFS clone. |
| **Host `/etc/pf.conf` Clobber or `set skip on lo0` Blindspot** | Breaking SSH to FreeBSD server or breaking `kube-apiserver -> metrics-server` ClusterIP | Track C never overwrites host rules (uses marked anchor block + `pfctl -nf` syntax check before load) and uses dedicated `k3lo0` loopback clone so `set skip on lo0` remains safe. |
| **ZFS Clone Dependency Deadlock on Image Prune** | `zfs destroy layer@ro` fails while any container clone exists | Track B tracks container -> `ChainID` refs and destroys container clones before pruning unreferenced leaf-to-root `@ro` layer snapshots. |
| **Console Socket `SUNPATHLEN` (104-byte FreeBSD Limit)** | `ocijail --console-socket` fails if `/var/run/...` path exceeds 103 bytes | Track B allocates PTY sockets under `/tmp/k3f-<8char>.sock` (`<= 25` bytes) with `0700` parent dir and unlinks immediately after `SCM_RIGHTS` FD receipt. |
