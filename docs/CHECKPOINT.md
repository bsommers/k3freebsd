# Checkpoint — `k3freebsd`

**Updated:** 2026-12-29T22:03:00-05:00

## Goal & User Decisions (Verbatim)
- `"Go with Option A. Let's write a detailed plan and research as needed first. write plans that can run in parallel. mark first major milestone (working alpha or MVP?). go"`
- `"- we have a VM and tools locally to run FreeBSD VM on monster and om1 (~src , listed in registry, in MCP servers on monster)"`
- `"Execute Wave 0 and launch Wave 1 parallel tracks from docs/CHECKPOINT.md\" (and confirm whether VM boot on monster and/or om1 is authorized for the M1 Alpha gate)."`

## Completed Work
1. **Wave 0 (`Task 0.1` in `docs/plans/00-MASTER-ARCHITECTURE-AND-CONTRACTS.md`) — COMPLETE & VERIFIED:**
   - Initialized git repository on branch `main`.
   - Created `go.mod` (`module github.com/bsommers/k3freebsd`, `go 1.26.0`), `.gitignore`, `pkg/execseam/{runner.go,runner_test.go}`, `pkg/contracts/{contracts.go,contracts_test.go}`, and `scripts/verify.sh`.
   - Verified RED -> GREEN TDD cycle and `./scripts/verify.sh full` (`freebsd/amd64`, `freebsd/arm64`, `linux/amd64` `CGO_ENABLED=0` cross-builds + `go test -race -coverprofile=coverage.out ./...` PASS).
2. **Wave 1 Parallel `cvm` Docker Sandboxes (`agent=agy`, `backend=docker`) — LAUNCHED:**
   - **Track A (`docs/plans/01-TRACK-A-CONTROL-PLANE-AND-CLI.md`, Tasks A1–A4):** `cmd/k3freebsd/**`, `pkg/config/**`, `pkg/certs/**`, `pkg/executor/**`, `pkg/dns/**`, `pkg/addons/**`, `pkg/doctor/**` -> `/home/bill/.gemini/antigravity-cli/brain/acd70404-a3e3-4250-afa8-15f96007f457/scratch/cvm-track-a`
   - **Track B (`docs/plans/02-TRACK-B-RUNTIME-OCIJAIL-ZFS-RCTL.md`, Tasks B1–B4):** `pkg/oci/**`, `pkg/storage/**`, `pkg/rctl/**`, `pkg/ocijail/**`, `pkg/runtime/**` -> `/home/bill/.gemini/antigravity-cli/brain/acd70404-a3e3-4250-afa8-15f96007f457/scratch/cvm-track-b`
   - **Track C (`docs/plans/03-TRACK-C-FREEBSD-NET-VNET-PF.md`, Tasks C1–C3):** `pkg/netbsd/**` -> `/home/bill/.gemini/antigravity-cli/brain/acd70404-a3e3-4250-afa8-15f96007f457/scratch/cvm-track-c`
   - **Track D (`docs/plans/04-TRACK-D-VKPROVIDER-STREAMING-AND-ALPHA-HARNESS.md`, Tasks D1–D2 + `scripts/vm-alpha-e2e.sh`):** `pkg/vk/**`, `pkg/provisioner/**`, `scripts/vm-alpha-e2e.sh` -> `/home/bill/.gemini/antigravity-cli/brain/acd70404-a3e3-4250-afa8-15f96007f457/scratch/cvm-track-d` (`Task D3` `pkg/wiring/alpha.go` merges after Tracks A–D complete).

## Dead Ends & Mitigations Recorded
- `cvm-agent-agy` Docker base image (`ubuntu:24.04`) does not pre-install `/usr/local/go`; mitigated by bootstrapping official `go1.26.0.linux-amd64.tar.gz` into `$HOME/.local/go` inside each `cvm` sandbox and adding `${HOME}/.local/go/bin` to `scripts/verify.sh`.

## Authorizations & Pending User Confirmation
- **Pending confirmation:** User authorization to boot FreeBSD 15.1 KVM VMs on `monster` (`freebsd-dev`, `bsd1`) and/or `om1` (`freebsd-dev`) for live kernel verification and the **★ `M1: Working Alpha` Gate** (`scripts/vm-alpha-e2e.sh`). Zero VMs started yet.

## Exact Next Commands (Once Wave 1 `cvm` Workers Complete)
1. Inspect diffs and copy disjoint owned paths from `scratch/cvm-track-{a,b,c,d}` into `/home/bill/src/infra/k3freebsd`, run `go mod tidy` across unioned dependencies, implement `Task D3` (`pkg/wiring/alpha.go`), and run `./scripts/verify.sh full`.
2. Upon user VM-boot authorization, run live FreeBSD 15.1 kernel & `M1: Working Alpha` verification (`./scripts/vm-alpha-e2e.sh` on `monster:freebsd-dev` and/or `VM_HOST=om1 ./scripts/vm-alpha-e2e.sh`).
