# Checkpoint — `k3freebsd`

**Updated:** 2026-12-29T22:22:00-05:00

## Goal & User Decisions (Verbatim)
- `"Go with Option A. Let's write a detailed plan and research as needed first. write plans that can run in parallel. mark first major milestone (working alpha or MVP?). go"`
- `"- we have a VM and tools locally to run FreeBSD VM on monster and om1 (~src , listed in registry, in MCP servers on monster)"`
- `"Execute Wave 0 and launch Wave 1 parallel tracks from docs/CHECKPOINT.md\" (and confirm whether VM boot on monster and/or om1 is authorized for the M1 Alpha gate)."`

## Completed Work (Wave 0 + Wave 1 Tracks A, B, C, D + M1 Wiring — 100% GREEN)
1. **Wave 0 (`Task 0.1`):** Initialized `main` branch, `go.mod` (`go 1.26.0`), `pkg/execseam`, `pkg/contracts`, `scripts/verify.sh`.
2. **Wave 1 Parallel Tracks (Executed Concurrently Across 4 Isolated `git worktree` Branches & Merged Into `main`):**
   - **Track A (`cmd/k3freebsd`, `pkg/{config,certs,executor,dns,addons,doctor}`):** Pure-Go ECDSA/RSA PKI & kubeconfigs, workdir flock + process-group `Supervisor` (`kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`), authoritative `kube-dns` (`A`/`AAAA`/`SRV`/`PTR`), idempotent bootstrap manifest reconciler, `doctor`, and CLI (`server`, `status`, `doctor`, `hook net-setup`).
   - **Track B (`pkg/{oci,storage,rctl,ocijail,runtime}`):** `go-containerregistry` multi-arch puller + whiteout/traversal-hardened tar extractor, ZFS `ChainID` `@ro` snapshotter (`refquota`, sparse file-zpool auto-bootstrap, UFS fallback), `rctl(8)` CPU/RAM/proc limiter & stats parser, `ocijail` bundle generator (`org.freebsd.jail.vnet="new"`, `SUNPATHLEN`-safe `/tmp/k3f-*.sock` PTY `SCM_RIGHTS`), and 6-step panic-safe VNET teardown.
   - **Track C (`pkg/netbsd/{ipam,vnet,pf}` + `engine.go`):** Persistent crash-safe `/24` Pod IPAM, `k3fbsd0` bridge + `k3lo0` host-VIP loopback clone (`ADR-01`) + VNET `epair` lifecycle, and non-clobber `/etc/pf.conf` anchor delegation + pure `rdr` (no `pass`, `ADR-02`), hairpin NAT, NodePort, and `pfctl -nf` validation.
   - **Track D + `Task D3` M1 Integration (`pkg/{vk,provisioner,wiring}`, `e2e/alpha`, `scripts/{vm-alpha-e2e.sh,build-payload-freebsd.sh}`):** `virtual-kubelet v1.14.1` provider + HTTPS streaming mux (`/containerLogs`, `/exec`, `/attach`, `/portForward`, `/stats/summary` `stats/v1alpha1` for `metrics-server` & `k9s`), dynamic `k3freebsd.io/zfs-local` PVC provisioner, full `StartAlphaNodeStack` + `ReconcileServicesAndDNSOnce` wiring into `cmd/k3freebsd`, and cross-OS FreeBSD E2E runner.
3. **Verification Gate Output (`./scripts/verify.sh full`):**
   - `gofmt` + `go vet ./...`: PASS
   - `CGO_ENABLED=0` cross-builds (`freebsd/amd64`, `freebsd/arm64`, `linux/amd64`): PASS (`dist/freebsd-amd64/k3freebsd` and `dist/freebsd-arm64/k3freebsd` statically linked FreeBSD ELF binaries verified)
   - `go test -race -count=1 -coverprofile=coverage.out ./...`: **22/22 packages PASS**, **`80.6%` total statement coverage**

## Dead Ends Recorded (Do Not Retry)
1. `cvm --backend docker --agent agy`: headless container hit interactive `agy 1.5.29` OAuth login timeout (`60s`) despite staged `antigravity-oauth-token`.
2. `invoke_subagent(..., Workspace="branch")` immediately after `git init` in the same session: language server only indexes `.git` at workspace open; solved cleanly with `git worktree add` + `invoke_subagent(..., Workspace="inherit")`. (Now that `.git` exists on disk, future fresh sessions detect `.git` at open.)

## Working Tree, Background Jobs & VM State
- **Git branch:** `main`, clean working tree, all temporary worktrees (`wt-track-*`) and subagents pruned.
- **Background jobs / VMs:** Zero running background tasks; zero VMs booted on `monster` or `om1`.

## Pending Authorization & Exact Next Commands (Resume From Fresh Session)
1. **Confirm VM boot authorization** on `monster` (`freebsd-dev` and/or `bsd1`) and/or `om1` (`freebsd-dev`).
2. **Execute ★ `M1: Working Alpha` Live FreeBSD 15.1 Gate:**
   ```bash
   # Local FreeBSD 15.1 VM on monster:
   VM_HOST=monster VM_NAME=freebsd-dev ./scripts/vm-alpha-e2e.sh
   # And/or parallel clean-room FreeBSD 15.1 VM on om1:
   VM_HOST=om1 VM_NAME=freebsd-dev ./scripts/vm-alpha-e2e.sh
   ```
3. **After `M1` passes:** Launch **Wave 2** (3 parallel zero-overlap tracks `E1`, `E2`, `E3` in `docs/plans/05-TRACK-E-MVP-MESH-NETPOL-MULTI-RUNTIME.md`) toward **`M2: Multi-Node & Multi-Runtime MVP`**.
