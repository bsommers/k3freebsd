# AGENTS.md — k3freebsd

Canonical instructions for AI coding agents and contributors working on `k3freebsd`.

## What This Is & Milestone Scope
`k3freebsd` is a single-binary, pure-Go (`CGO_ENABLED=0`) Kubernetes distribution for FreeBSD 14.3/15.x that supervises upstream Kubernetes control-plane binaries over `kine` (SQLite WAL) and runs pods via `virtual-kubelet v1.14.1`.
- **M1 (Working Alpha — current baseline):** Single-node `k3freebsd server` with native FreeBSD VNET jails (`ocijail`), ZFS `ChainID` CoW + `refquota` (or sparse file-zpool / UFS fallback), `rctl(8)`, `k3fbsd0` bridge + `k3lo0` + `pf` ClusterIP/NodePort/hairpin NAT, `kube-dns`, dynamic `k3freebsd.io/zfs-local` PVCs, `metrics-server` `/stats/summary`, and `k9s` compatibility (`logs`, `exec`, `port-forward`).
- **M2 (Multi-Node & Multi-Runtime MVP — Wave 2):** `k3freebsd agent` + `if_wg(4)` (`k3wg0`) `MeshPeer` mesh (`E1`), `pf` `NetworkPolicy` + `HelmChart` + `rc.d` (`E2`), and `Linuxulator` + `bhyve` UEFI UKI `virtio-console` micro-VMs (`E3`).

## Copy-Pastable Commands
```bash
# 1. Fast gate (gofmt, go vet, 3-target cross-build, pkg unit tests -race) — PASS = done for pkg edits
./scripts/verify.sh quick

# 2. Full gate (adds cmd/ and e2e/ tests + coverage.out) — required before commit
./scripts/verify.sh full

# 3. Single package / single test
go test -race -v ./pkg/runtime -run TestCreateAndDeletePod

# 4. Manual 3-target cross-compile check
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=freebsd GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...

# 5. Cross-compile FreeBSD kine + K8s control-plane + metrics-server payload
./scripts/build-payload-freebsd.sh

# 6. Live FreeBSD 15.1 VM M1 E2E gate (ONLY after explicit VM boot authorization)
VM_HOST="${VM_HOST:-local}" VM_NAME="${VM_NAME:-freebsd-dev}" ./scripts/vm-alpha-e2e.sh
```
On any `verify.sh` failure, read only the failing package/test output and fix before continuing.

## Architecture Map & Where New Code Goes
- `cmd/k3freebsd`: CLI entrypoint (`server`, `status`, `doctor`, `hook net-setup`).
- `pkg/contracts`: Frozen cross-track interfaces (`RuntimeBackend`, `VolumeManager`, `NetworkBackend`) & `CodedError`.
- `pkg/execseam`: OS command seam (`OSRunner` / `FakeRunner`) for all FreeBSD utilities.
- `pkg/{config,certs,executor,dns,addons,doctor}` *(Track A)*: PKI, `kine`+K8s supervisor, `kube-dns`, bootstrap addons, `doctor`.
- `pkg/{oci,storage,rctl,ocijail,runtime}` *(Track B)*: OCI pull/extract, ZFS `ChainID`/UFS, `rctl`, `ocijail` bundle + PTY, runtime backend.
- `pkg/netbsd/{ipam,vnet,pf}` + `pkg/netbsd/engine.go` *(Track C)*: `/24` IPAM, `k3fbsd0`+`k3lo0`+`epair`, `pfctl` anchors/NAT/VIPs.
- `pkg/{vk,provisioner,wiring}` & `e2e/alpha` *(Track D)*: Virtual-Kubelet provider/streaming, ZFS PVC controller, `StartAlphaNodeStack` wiring.
- Wave 2 targets *(not yet implemented)*: `pkg/{apis/netv1,mesh,agent}` (`E1`), `pkg/{netbsd/netpol,apis/helmv1,helm,rcd}` (`E2`), `pkg/runtime/{linuxulator,bhyve}` + `cmd/k3freebsd-guest-agent` (`E3`).

## Hard Invariants & FreeBSD Pitfalls
- **OS Seam Mandate:** Never call `os/exec.Command` directly outside `pkg/execseam`; route all FreeBSD CLI calls through `execseam.Runner` so `FakeRunner` tests pass on Linux without root.
- **ADR-01 (`k3lo0` `PF_IN`):** `pf` evaluates `rdr` only on `PF_IN` and hosts often set `set skip on lo0`. Bind `ClusterIP/32` VIPs on cloned `k3lo0` so host-to-ClusterIP traffic hits `PF_IN`.
- **ADR-02 (Pure `rdr`):** Never emit `rdr pass`; it skips filter anchors and breaks `NetworkPolicy`. Emit `rdr` + explicit `pass`.
- **ADR-03 (6-Step VNET Teardown & `ocijail`):** `ocijail` reads `annotations` (`org.freebsd.jail.vnet: "new"`), not top-level `"freebsd"`. Teardown order is strictly: kill jailed PIDs -> teardown `epair` + `pf` -> `ocijail delete --force` -> `rctl -r` -> destroy ZFS clone -> remove pod dir.
- **ADR-04 (ZFS `ChainID` & `refquota`):** Key layer datasets by OCI `ChainID` (not `diff_id`), enforce limits via `refquota`, and auto-bootstrap sparse `zpool.img` or UFS fallback on UFS hosts.
- **ADR-05 & K8s Payload Shim:** Keep `CGO_ENABLED=0`. Upstream `kubernetes` needs `pkg/securitycontext/util_darwin.go` copied to `util_freebsd.go` (handled by `scripts/build-payload-freebsd.sh`).
- **`SUNPATHLEN` (104B):** `ocijail --console-socket` paths must use `pkg/ocijail.AllocConsoleSocketPath()` (`/tmp/k3f-<8hex>.sock`, `<= 32` bytes).
- **`/etc/pf.conf` Non-Clobber:** Only manage marked `# BEGIN k3freebsd-*` / `# END k3freebsd-*` anchor blocks; validate sub-anchors with `pfctl -nf -` first.
- **`kern.racct.enable="1"`:** Required in `/boot/loader.conf` (with reboot) on FreeBSD hosts for `rctl(8)`.

## Verification, Portability, Local CI & Checkpoint Cadence
- **Portability (`keeping-repos-portable`):** Never commit absolute user-home paths (`$HOME`-expanded paths, macOS/Windows user dirs) or private hostnames. Resolve scripts via `BASH_SOURCE[0]` and external tools via env vars (e.g., `SWE_SKILLS_ROOT="${SWE_SKILLS_ROOT:-../swe-skills-2}"`).
- **Tool discovery:** If `swe-skills` is available, query `python3 "${SWE_SKILLS_ROOT:-../swe-skills-2}/scripts/tool-registry.py" recommend --task "<task>"`.
- **Local CI first:** Run `./scripts/verify.sh full` locally before pushing; conserve hosted GitHub Actions CI minutes.
- **Confirm outward actions:** Ask before `git push`, tagging, publishing, deleting external state, booting VMs, or writing outside this repo.
- **Checkpoints & Subagents:** Refresh `docs/CHECKPOINT.md` at wave/phase/commit boundaries. Subagents stay terse: report status, changed paths, verify output, and blockers only. See [Developer Guide](docs/developer-guide.md) and [AI Agent Guide](docs/ai-agent-guide.md).
