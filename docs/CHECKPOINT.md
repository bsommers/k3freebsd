# Checkpoint — `k3freebsd`

**Updated:** 2026-12-29T22:06:00-05:00

## Goal & User Decisions (Verbatim)
- `"Go with Option A. Let's write a detailed plan and research as needed first. write plans that can run in parallel. mark first major milestone (working alpha or MVP?). go"`
- `"- we have a VM and tools locally to run FreeBSD VM on monster and om1 (~src , listed in registry, in MCP servers on monster)"`
- `"Execute Wave 0 and launch Wave 1 parallel tracks from docs/CHECKPOINT.md\" (and confirm whether VM boot on monster and/or om1 is authorized for the M1 Alpha gate)."`

## Completed Work
1. **Wave 0 (`Task 0.1` in `docs/plans/00-MASTER-ARCHITECTURE-AND-CONTRACTS.md`) — COMPLETE & COMMITTED (`main` @ `d5a80ae`):**
   - Initialized git repository on `main`, created `go.mod` (`go 1.26.0`), `.gitignore`, `pkg/execseam/{runner.go,runner_test.go}`, `pkg/contracts/{contracts.go,contracts_test.go}`, and `scripts/verify.sh`.
   - `./scripts/verify.sh full` passed (`freebsd/amd64`, `freebsd/arm64`, `linux/amd64` `CGO_ENABLED=0` builds + `-race` tests).
2. **Wave 1 Parallel Subagents (`invoke_subagent` on 4 isolated `git worktree` branches) — RUNNING:**
   - **Track A (`wave1/track-a`):** `wt-track-a` -> `cmd/k3freebsd/**`, `pkg/config/**`, `pkg/certs/**`, `pkg/executor/**`, `pkg/dns/**`, `pkg/addons/**`, `pkg/doctor/**`
   - **Track B (`wave1/track-b`):** `wt-track-b` -> `pkg/oci/**`, `pkg/storage/**`, `pkg/rctl/**`, `pkg/ocijail/**`, `pkg/runtime/**`
   - **Track C (`wave1/track-c`):** `wt-track-c` -> `pkg/netbsd/**`
   - **Track D (`wave1/track-d`):** `wt-track-d` -> `pkg/vk/**`, `pkg/provisioner/**`, `scripts/vm-alpha-e2e.sh` (`Task D3` `pkg/wiring/alpha.go` merges after Tracks A–D complete)

## Dead Ends Recorded (Do Not Retry)
1. `cvm --backend docker --agent agy`: `agy 1.5.29` inside the headless Docker container requires interactive OAuth keyring authentication (`Error: authentication timed out` after 60s) even when `~/.gemini/antigravity-cli/antigravity-oauth-token` is staged.
2. `invoke_subagent(..., Workspace="branch")`: fails mid-session right after `git init` because the language server only detects `.git` at workspace-open time. Resolved cleanly via 4 native `git worktree` branches (`wave1/track-{a,b,c,d}`) under `scratch/wt-track-{a,b,c,d}` with `invoke_subagent(..., Workspace="inherit")`.

## Authorizations & Pending User Confirmation
- **Awaiting user reply:** Whether VM boot on `monster` (`freebsd-dev`, `bsd1`) and/or `om1` (`freebsd-dev`) is authorized for live kernel verification and the **★ `M1: Working Alpha` Gate** (`scripts/vm-alpha-e2e.sh`). Zero VMs booted yet.

## Exact Next Commands (When 4 Subagents Report Back)
1. Merge `wave1/track-{a,b,c,d}` into `main`, reconcile unioned `go.mod`/`go.sum` (`go mod tidy`), add `pkg/wiring/alpha.go` (`Task D3`), run `./scripts/verify.sh full`, and prune `scratch/wt-track-*` worktrees.
2. Once VM boot authorization is confirmed, execute `./scripts/vm-alpha-e2e.sh` on `monster:freebsd-dev` (and/or `VM_HOST=om1 ./scripts/vm-alpha-e2e.sh`).
