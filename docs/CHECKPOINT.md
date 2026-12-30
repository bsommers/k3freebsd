# Checkpoint — `k3freebsd`

**Updated:** 2026-12-29T23:00:00-05:00

## Goal & User Decisions (Verbatim)
- `"Go with Option A. Let's write a detailed plan and research as needed first. write plans that can run in parallel. mark first major milestone (working alpha or MVP?). go"`
- `"Execute Wave 0 and launch Wave 1 parallel tracks from docs/CHECKPOINT.md"`
- `"VM authorization decision = yes; andrun the M1 gate"`
- `"use the best model for the job and to conserve token and weekly usage limits"`
- `"make public remote k3freebsd ; git commit and push ; do /documenation purpose, system architecture, developer guides, ai agent guides, user documentation"`

## Completed Work (`M1: Working Alpha` Live Gate + Full Documentation Suite — 100% GREEN)
1. **★ FIRST MAJOR MILESTONE — `M1: Working Alpha` Live FreeBSD 15.1-RELEASE-p8 Gate (`scripts/vm-alpha-e2e.sh`):**
   - Cross-compiled static `CGO_ENABLED=0` `freebsd/amd64` payload (`kine v0.18.0`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `kubectl` `v1.37.4`, `metrics-server v0.7.2`) and `k3freebsd`.
   - `k3freebsd doctor`: `[PASS] kern.racct.enable 1`, `[PASS] ocijail`, `[PASS] pf`.
   - `k3freebsd server`: control plane + `NodeReady=True` (`kubernetes.io/os=freebsd`, `INTERNAL-IP=10.0.2.15`) in **`2s`** (`<15s` gate); `k3freebsd status` verified all 5 supervised components (`kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `metrics-server`).
   - Workloads & storage: scheduled native FreeBSD `ocijail` VNET pods (`freebsd-httpd` mounting `nullfs -o ro` `ConfigMap` + `WaitForFirstConsumer` `zfs-local` PVC with verified `refquota=128M`, and `docker.io/dougrabson/freebsd15-minimal:latest`).
   - DNS & `pf` networking: `kube-dns` (`10.43.0.10:53`), `Host -> ClusterIP` (`k3lo0` + `pf` translation), `Pod -> ClusterIP`, `Hairpin NAT` (`Pod -> own Service ClusterIP`), and `NodePort` (`10.0.2.15:<nodePort>`) all verified.
   - Streaming, metrics & `k9s`: `kubectl logs`, `kubectl logs -f`, `kubectl exec`, `kubectl exec -it` (PTY + `TIOCSWINSZ`), `kubectl port-forward`, `kubectl top nodes`, `kubectl top pods` (`/stats/summary` + `/metrics/resource`), `k9s info`, and live PTY `k9s --readonly` all passed.
   - Zero-leak teardown: deleting pods, Service, PVC, and ConfigMap left `0` jails (`jls -n`), `0` `veth_`/`epair` interfaces, `0` pod mounts, `0` `rctl` rules, and `0` residual container/PVC ZFS datasets.
2. **Comprehensive Documentation & Multi-Format Diagram Suite:**
   - Root & hub: `README.md`, `docs/README.md`
   - Purpose & architecture: `docs/purpose.md`, `docs/architecture.md`
   - User & operator guides: `docs/user-guide.md`, `docs/running.md`, `docs/how-to.md`
   - Developer & AI agent guides: `docs/developer-guide.md`, `docs/ai-agent-guide.md`, `AGENTS.md`, `CLAUDE.md`, `GEMINI.md`
   - Diagrams (ASCII, Mermaid `.mmd`, native draw.io XML `.drawio`): `docs/diagrams/{README.md,ascii_architecture.txt,architecture.mmd,execution_flow.mmd,pod_vnet_lifecycle.mmd,architecture.drawio,execution_flow.drawio,storage_and_network.drawio}`
3. **Local Verification & Portability Gates:**
   - `./scripts/verify.sh full`: PASS (`gofmt`, `go vet`, `freebsd/amd64` + `freebsd/arm64` + `linux/amd64` `CGO_ENABLED=0` builds, 22/22 packages `-race` PASS, `78.1%` total statement coverage)
   - `./scripts/vm-alpha-e2e.sh`: PASS (`69.58s`, exit `0`)
   - Portability & XML checks: PASS (`0` personal paths/secrets; all `.drawio` XML files validated)

## Dead Ends & Durable Lessons Recorded (Do Not Retry)
1. `kine v0.13.9` required CGO (`go-sqlite3`); **`kine v0.18.0`** uses pure-Go `modernc.org/sqlite` under `CGO_ENABLED=0`.
2. Upstream `kubernetes v1.35–v1.37` omits `pkg/securitycontext/util_freebsd.go` (only `util_darwin.go`/`util_windows.go`/`util_linux.go` exist); copying `util_darwin.go` to `util_freebsd.go` during `scripts/build-payload-freebsd.sh` enables unmodified pure-Go FreeBSD cross-compilation.
3. FreeBSD `pf` host-to-`ClusterIP`/`NodePort` replies require `route-to (lo0 127.0.0.1) ... flags A/A no state` on `k3fbsd0` so `pf` un-RDRs the source back to `ClusterIP` on `lo0` `PF_OUT` (implemented in `pkg/netbsd/pf/compiler.go`).
4. `cvm --backend docker --agent agy` hits interactive OAuth login timeout in headless containers; use native `invoke_subagent` with adaptive model tiers (`flash_lite` / `flash` / `pro`) + disjoint file ownership or `git worktree`.

## Working Tree, Remote, Background Jobs & VM State
- **Git branch & remote:** `main` pushed to public GitHub remote `https://github.com/bsommers/k3freebsd`.
- **Background jobs & VMs:** Zero active subagents or background tasks; `freebsd-dev` KVM guest cleanly stopped (`pre-k3freebsd-m1` snapshot retained for rollback if ever needed).

## Next Milestone (Resume From Fresh Session)
Start a fresh session (`/exit` or `Ctrl+D`) to reset context window tokens, then execute **Wave 2** (`docs/plans/05-TRACK-E-MVP-MESH-NETPOL-MULTI-RUNTIME.md`) across 3 parallel `Model: "flash"` subagents (with `Model: "pro"` architectural/security review at merge) toward **`M2: Multi-Node & Multi-Runtime MVP`**:
- **Track E1 (`pkg/apis/netv1`, `pkg/mesh`, `pkg/agent`, `e2e/mesh`):** `k3freebsd agent --server --token` join + in-kernel `if_wg(4)` (`k3wg0`) `MeshPeer` encrypted multi-node mesh.
- **Track E2 (`pkg/netbsd/netpol`, `pkg/apis/helmv1`, `pkg/helm`, `pkg/rcd`):** Per-pod `pf` `NetworkPolicy` (`in/out on veth_*`), `HelmChart` CRD controller, and `/usr/local/etc/rc.d/k3freebsd` service installer.
- **Track E3 (`pkg/runtime/linuxulator`, `pkg/runtime/bhyve`, `cmd/k3freebsd-guest-agent`):** `RuntimeClass: linux` (`Linuxulator`) and `RuntimeClass: vm` (`bhyve` UEFI UKI micro-VM over `virtio-console` HTTP/2 gRPC).
