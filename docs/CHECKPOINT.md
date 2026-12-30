# Checkpoint — `k3freebsd`

**Updated:** 2026-12-29

## Goal & User Decisions (Verbatim)
- `"Go with Option A. Let's write a detailed plan and research as needed first. write plans that can run in parallel. mark first major milestone (working alpha or MVP?). go"`
- `"- we have a VM and tools locally to run FreeBSD VM on monster and om1 (~src , listed in registry, in MCP servers on monster)"`

## Verified Farm, VM & MCP Inventory (`ai-dev-build --json doctor`: `ok=true`, age `90s`, 3 hosts, 15 VMs, 290 tools)
- **`monster` (local host, `linux/x86_64`, 32 CPUs, ~81 GiB free RAM):**
  - FreeBSD 15.1 KVM VMs (`qemu:///session`, currently `shut off`): **`freebsd-dev`** (8 vCPU / 16 GiB, nested AMD-V `svm=1`, `~/src/infra/prov-vms/prov-vm`) and **`bsd1`** (8 vCPU / 16 GiB, `virsh`), plus `~/src/vms/scripts` (`freebsd-kvm`) and `~/src/infra/win-devvm/bsd-vm.sh`.
  - MCP servers on `monster`: **`cvm`** (`cvm_run_task`, `cvm_create_sandbox`, `cvm_exec`, `cvm_list_sandboxes` — live), **`cvm-fleet`** (`cvmd` REST fleet wrapper — `cvmd` currently stopped), `repograph-mcp`, `codegraph`, `ontology-mcp`.
  - Farm & build CLIs on `monster`: `ai-dev-build`, `build-relay`, `build-tooling`, `cvm`, `prov-vm`.
- **`om1` (remote verified farm host via `monster`, `linux/x86_64`, 24 CPUs, ~52 GiB free RAM):**
  - FreeBSD KVM VM (`qemu:///session`): **`freebsd-dev`**, plus `cvm`, `virsh`, `qemu-system-x86_64`, `go`, `docker`, `podman`.
  - Enables **3-way parallel FreeBSD kernel VM testing** (`monster:freebsd-dev` + `monster:bsd1` + `om1:freebsd-dev`) with zero VM contention, plus true **cross-physical-host** `if_wg` WireGuard `MeshPeer` verification in `M2`.
- **`bigmac` (`macos/arm64` via `monster`):** `qemu-system-aarch64` + `go` 1.27.3 for optional `freebsd/arm64` guest verification via `bsd-vm.sh`.

## Completed Research & Parallel Plans (`docs/plans/00..05`, 60 Disjoint Owned Files)
1. **Milestone Gate:** Marked **★ `M1: Working Alpha`** as the **First Major Milestone** (single-node `k3freebsd server` + native VNET jail pods + ZFS CoW/PVC + `pf`/`k3lo0` VIPs + `k9s` live green), followed by **`M2: Multi-Node & Multi-Runtime MVP`** (3-node `monster`+`om1` `if_wg` mesh + `pf` `NetworkPolicy` + `RuntimeClass: freebsd|linux|vm`).
2. **6 Kernel ADRs Baked Into Contracts (`docs/plans/00-MASTER-ARCHITECTURE-AND-CONTRACTS.md`):**
   - `ADR-01`: `k3lo0` loopback clone for host->`ClusterIP` `pf` `PF_IN` `rdr` (immune to `set skip on lo0`).
   - `ADR-02`: Pure `rdr` (without `pass`) + `pfil_member=1` so `NetworkPolicy` works on `veth_<pod>`.
   - `ADR-03`: `ocijail` `org.freebsd.jail.*` annotations & 6-step panic-safe VNET teardown.
   - `ADR-04`: ZFS `ChainID` `@ro` layers + `refquota` + automatic sparse-file `k3pool` bootstrap on UFS cloud VMs.
   - `ADR-05`: `execseam.Runner` seam + `CGO_ENABLED=0` `freebsd/{amd64,arm64}` + `linux/amd64` compile gate (`scripts/verify.sh`).
   - `ADR-06`: `bhyve` `BHYVE_UEFI.fd` UKI + `virtio-console` HTTP/2 gRPC (`virtio-vsock` absent in FreeBSD base).
3. **Working Tree & Process State:**
   - Docs-only (`AGENTS.md`, `docs/RESEARCH_REPORT.md`, `docs/CHECKPOINT.md`, `docs/plans/00..05.md`); `git init` not run yet (planned as Step 1 of Wave 0 `Task 0.1`); zero VMs started and zero background jobs running.

## Exact Next Commands (Resume From Fresh Session)
1. Execute **Wave 0 (`Task 0.1`)** in `docs/plans/00-MASTER-ARCHITECTURE-AND-CONTRACTS.md` (`git init`, `go.mod`, `pkg/execseam`, `pkg/contracts`, `./scripts/verify.sh full`).
2. Dispatch **4 parallel `cvm_run_task` (`backend="docker"`, `agent="agy"`) workers** on `monster` for Wave 1 (`docs/plans/01..04`), assigning live kernel tests across the 3 FreeBSD VMs in parallel once authorized (`monster:freebsd-dev` -> Track B/D, `monster:bsd1` -> Track C, `om1:freebsd-dev` -> clean-room `M1` rehearsal via `VM_HOST=om1 ./scripts/vm-alpha-e2e.sh`).
