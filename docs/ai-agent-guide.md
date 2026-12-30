# `k3freebsd` AI Agent Guide

Operational handbook for autonomous and interactive AI coding agents working on `k3freebsd`.

---

## 1. 30-Second Repository Assimilation Workflow

Execute these three steps at the start of any fresh session before designing or editing code:

1. Read [`AGENTS.md`](../AGENTS.md) for canonical commands, milestones (`M1` Alpha vs `M2` MVP), architecture map, and hard invariants.
2. Read [`docs/CHECKPOINT.md`](CHECKPOINT.md) to verify current branch state, completed waves, recorded dead ends (do not retry them), and pending gates.
3. Run the fast local baseline gate:
   ```bash
   ./scripts/verify.sh quick
   ```
   `PASS: verify.sh (quick)` confirms clean formatting, `go vet`, 3-target cross-builds (`freebsd/amd64`, `freebsd/arm64`, `linux/amd64`), and passing `./pkg/...` `-race` tests.

---

## 2. Wave & Parallel Zero-Overlap Track Architecture

`k3freebsd` partitions work into strictly disjoint file ownership zones so multiple subagents or worktrees execute in parallel without merge conflicts. Integration happens solely through frozen interfaces in `pkg/contracts` and composition in `pkg/wiring`.

```mermaid
flowchart LR
    W0["Wave 0: Foundation<br/>go.mod, pkg/contracts, pkg/execseam, scripts/verify.sh"]
    subgraph W1["Wave 1: Concurrent Zero-Overlap Tracks (M1)"]
        TA["Track A<br/>cmd/k3freebsd, pkg/config, pkg/certs,<br/>pkg/executor, pkg/dns, pkg/addons, pkg/doctor"]
        TB["Track B<br/>pkg/oci, pkg/storage, pkg/rctl,<br/>pkg/ocijail, pkg/runtime"]
        TC["Track C<br/>pkg/netbsd/ipam, pkg/netbsd/vnet,<br/>pkg/netbsd/pf, pkg/netbsd"]
        TD["Track D<br/>pkg/vk, pkg/provisioner, pkg/wiring,<br/>e2e/alpha, scripts/vm-alpha-e2e.sh"]
    end
    M1{{"M1 Gate: Single-Node Alpha"}}
    subgraph W2["Wave 2: Concurrent Zero-Overlap Tracks (M2)"]
        TE1["Track E1: Agent Join & if_wg Mesh<br/>pkg/apis/netv1, pkg/mesh, pkg/agent, e2e/mesh"]
        TE2["Track E2: pf NetworkPolicy, Helm & rc.d<br/>pkg/netbsd/netpol, pkg/apis/helmv1, pkg/helm, pkg/rcd"]
        TE3["Track E3: Linuxulator & bhyve VM<br/>pkg/runtime/linuxulator, pkg/runtime/bhyve,<br/>cmd/k3freebsd-guest-agent"]
    end
    W0 --> TA & TB & TC & TD --> M1 --> TE1 & TE2 & TE3
```

### Track Ownership Rules for Agents

- **Never edit outside your assigned track paths.** If a task needs a cross-track hook or interface change, stop and escalate rather than modifying another track's packages.
- **No cross-track imports during Wave development:** Tracks A–D import only `pkg/contracts` and `pkg/execseam` (plus external Go dependencies). Only `pkg/wiring` imports Tracks A, B, C, and D together.
- **Parallel subagent isolation:** When dispatching parallel coding agents, assign each agent its own track and isolated workspace (`git worktree` or sandbox), then merge back cleanly before running `./scripts/verify.sh full`.

---

## 3. Non-Negotiable Architectural Invariants

1. **OS Seam Mandate (`pkg/execseam`):**
   - Route every FreeBSD system binary call (`ocijail`, `zfs`, `zpool`, `rctl`, `ifconfig`, `jexec`, `jail`, `route`, `pfctl`, `kldload`, `kldstat`, `sysctl`, `mount_nullfs`, `umount`, `wg`, `bhyve`) through `execseam.Runner`.
   - Never call `os/exec.Command` directly in subsystem packages. Every OS call path must have deterministic `execseam.FakeRunner` unit coverage.
2. **Host `/etc/pf.conf` Non-Clobber Markers:**
   - Never overwrite existing host `/etc/pf.conf` rules.
   - `pkg/netbsd/pf.EnsureRootAnchorBlock` idempotently inserts only `# BEGIN k3freebsd-translation` / `# END k3freebsd-translation` (`nat-anchor "k3freebsd/*"`, `rdr-anchor "k3freebsd/*"`) and `# BEGIN k3freebsd-filter` / `# END k3freebsd-filter` (`anchor "k3freebsd/*"`).
   - Validate all generated rules with `pfctl -nf -` before loading `pfctl -a k3freebsd/<subanchor> -f -`.
3. **`k3lo0` `PF_IN` Translation (ADR-01):**
   - FreeBSD `pf` evaluates `rdr` only on `PF_IN`, and hosts commonly configure `set skip on lo0`.
   - Bind active `ClusterIP/32` aliases onto cloned loopback `k3lo0` so host-originated `ClusterIP` traffic enters `PF_IN` on `k3lo0` and triggers `rdr` + `nat` cleanly.
4. **Pure `rdr` Without `pass` (ADR-02):**
   - Emit pure `rdr` rules paired with explicit `pass` rules (never `rdr pass`). `rdr pass` sets `PF_PASS` and bypasses filter anchors, which would break M2 `pf` `NetworkPolicy` enforcement on `epair` interfaces.
5. **6-Step Panic-Safe VNET Teardown (ADR-03):**
   - Always execute `pkg/runtime.Backend.teardownRecord` in exact order:
     1. Kill jailed processes in reverse container order (`ocijail kill <id> KILL`).
     2. Teardown pod network (`epair` host interface destroy + `pf` cleanup + IPAM release) *before* jail deletion.
     3. Force-delete `ocijail` state (`ocijail delete --force <id>`).
     4. Remove `rctl` rules (`rctl -r`).
     5. Destroy ZFS/UFS rootfs clone (`DestroyRootfs`).
     6. Remove pod runtime directory (`os.RemoveAll(podDir)`).
6. **`SUNPATHLEN`-Safe Console Sockets:**
   - FreeBSD `SUNPATHLEN` is 104 bytes. Always allocate `ocijail --console-socket` paths via `pkg/ocijail.AllocConsoleSocketPath()` under `/tmp/k3f-<8hex>.sock` (enforced `<= 32` bytes by `MaxConsoleSocketLen`), with `0600` permissions and immediate cleanup after `SCM_RIGHTS` FD handoff.
7. **Repository Portability:**
   - Zero hardcoded user-home paths (`$HOME`-expanded paths, OS user directories) or private host/VM names in committed files, scripts, docs, or tests.
   - Use repo-relative paths (`SCRIPT_DIR`/`ROOT_DIR`) and environment variable overrides (`${SWE_SKILLS_ROOT:-...}`, `${VM_HOST:-...}`).

---

## 4. Adaptive Model Routing Strategy

Match subagent model tier to task complexity to minimize cost and latency:

| Tier | Recommended Use in `k3freebsd` |
| :--- | :--- |
| **`flash_lite`** | File/symbol lookups, directory scans, `gofmt`/`go vet` log triage, pointer-file updates, simple status checks |
| **`flash`** | Single-package TDD implementation with `FakeRunner`, unit tests, docs updates, running `./scripts/verify.sh` or authorized `./scripts/vm-alpha-e2e.sh` |
| **`pro` / `inherit`** | Cross-track architecture & `pkg/contracts` design, ADRs, tricky FreeBSD kernel/VNET/`pf` debugging, `pkg/wiring` integration, security & code review |

---

## 5. Context Window Hygiene, Checkpoints & Local CI Conservation

- **Targeted reading:** Locate symbols with `grep`/`rg` first and read only the needed line ranges instead of whole large files or multi-hundred-line plans.
- **Checkpoint cadence:** Refresh `docs/CHECKPOINT.md` at every milestone, wave transition, or major commit boundary (recording exact gate output, dead ends not to retry, and clean git/VM state) so a fresh session can resume without re-discovering context.
- **Local CI conservation:** Always run `./scripts/verify.sh quick` during iteration and `./scripts/verify.sh full` before commits/pushes. Never push trial commits to trigger hosted GitHub Actions CI.
- **Outward action gate:** Require explicit user confirmation before booting external VMs, pushing to remotes, tagging releases, or writing outside the repository.
