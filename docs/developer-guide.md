# `k3freebsd` Developer Guide

`k3freebsd` is a single-binary Kubernetes distribution for FreeBSD 14.3/15.x written in pure Go (`CGO_ENABLED=0`). It supervises unmodified upstream Kubernetes control-plane binaries over `kine` (pure-Go SQLite WAL) and schedules native FreeBSD VNET jails (`ocijail` + ZFS + `rctl` + `pf`) through `virtual-kubelet v1.14.1`.

---

## 1. Repository Layout & Package Dependency Hierarchy

Packages are strictly layered so core subsystems never import one another across track boundaries; only `pkg/wiring` composes them together for `cmd/k3freebsd`.

```mermaid
flowchart TD
    CMD["cmd/k3freebsd<br/>CLI (server, status, doctor, hook)"]
    WIR["pkg/wiring<br/>Alpha NodeStack & Service/DNS Reconciler"]
    E2E["e2e/alpha<br/>In-Memory Contract E2E Suite"]

    subgraph TrackA["Track A: Control Plane & Host Bootstrap"]
        CFG["pkg/config"]
        CRT["pkg/certs"]
        EXE["pkg/executor"]
        DNS["pkg/dns"]
        ADD["pkg/addons"]
        DOC["pkg/doctor"]
    end

    subgraph TrackB["Track B: Container Runtime & Storage"]
        OCI["pkg/oci"]
        STR["pkg/storage (zfs, ufs)"]
        RCT["pkg/rctl"]
        OJL["pkg/ocijail"]
        RUN["pkg/runtime"]
    end

    subgraph TrackC["Track C: FreeBSD Networking"]
        IPM["pkg/netbsd/ipam"]
        VNT["pkg/netbsd/vnet"]
        PF["pkg/netbsd/pf"]
        NET["pkg/netbsd (Engine)"]
    end

    subgraph TrackD["Track D: Kubelet & Storage Provisioner"]
        VK["pkg/vk"]
        PVC["pkg/provisioner"]
    end

    CTR["pkg/contracts<br/>Frozen Interfaces & Error Taxonomy"]
    SEAM["pkg/execseam<br/>OS Command Seam (OSRunner / FakeRunner)"]

    CMD --> WIR
    CMD --> TrackA
    WIR --> TrackA & TrackB & TrackC & TrackD
    E2E --> VK & PVC & CTR

    RUN --> OCI & STR & RCT & OJL
    NET --> IPM & VNT & PF

    TrackA & TrackB & TrackC & TrackD --> CTR
    TrackA & TrackB & TrackC --> SEAM
```

### Package Directory Reference

| Path | Responsibility | Key Types / Entrypoints |
| :--- | :--- | :--- |
| `cmd/k3freebsd` | CLI entrypoint (`server`, `status`, `doctor`, `hook net-setup`) | `runCLI`, `runServer`, `DefaultNodeStarter`, `DefaultNetSetupHook` |
| `pkg/contracts` | Frozen cross-track interfaces, domain models, and error taxonomy | `RuntimeBackend`, `VolumeManager`, `NetworkBackend`, `CodedError`, `ErrorCode` |
| `pkg/execseam` | Deterministic OS subprocess seam for privileged FreeBSD utilities | `Runner`, `OSRunner`, `FakeRunner`, `Spec`, `Result`, `RecordedCall` |
| `pkg/config` | Server configuration defaults, CIDR validation, host interface detection | `ServerConfig`, `DefaultServerConfig`, `Validate` |
| `pkg/certs` | Pure-Go ECDSA/RSA PKI generation and kubeconfig emission | `BundlePaths`, `EnsurePKI` |
| `pkg/executor` | Workdir `flock`, command-line builders, supervised process-group lifecycle | `Supervisor`, `ProcessState`, `Lock` |
| `pkg/dns` | Authoritative in-process Cluster DNS (`A`, `AAAA`, `SRV`, `PTR`) | `Resolver`, `ServiceRecord` |
| `pkg/addons` | Idempotent bootstrap Kubernetes manifests (`StorageClass`, RBAC, etc.) | `Reconcile` |
| `pkg/doctor` | Host kernel & tool readiness checks (`kern.racct.enable`, `ocijail`, `pf`) | `RunChecks`, `AllPassed` |
| `pkg/oci` | `go-containerregistry` image puller and traversal-hardened tar extractor | `Puller`, `ExtractLayer` |
| `pkg/storage` | ZFS `ChainID` `@ro` layer snapshotter (`refquota`, sparse pool) & UFS fallback | `Snapshotter`, `ZFSSnapshotter`, `UFSSnapshotter` |
| `pkg/rctl` | `rctl(8)` CPU (`pcpu`), memory (`memoryuse`), maxproc rules & stats parser | `Manager`, `ApplyLimits`, `RemoveLimits` |
| `pkg/ocijail` | OCI `config.json` generator (`org.freebsd.jail.vnet`), PTY `SCM_RIGHTS` socket | `ConsoleListener`, `AllocConsoleSocketPath`, `MaxConsoleSocketLen` |
| `pkg/runtime` | `contracts.RuntimeBackend` orchestration & 6-step panic-safe teardown | `Backend`, `CreatePod`, `DeletePod`, `ExecInContainer` |
| `pkg/netbsd/ipam` | Persistent crash-safe `/24` IPv4 pod IP allocator (`ipam.json`) | `Allocator`, `Allocate`, `Release` |
| `pkg/netbsd/vnet` | `k3fbsd0` bridge, `k3lo0` loopback clone, and `epair` jail attachment | `Manager`, `EnsureHostInterfaces`, `AttachPod`, `DetachPod` |
| `pkg/netbsd/pf` | Non-clobber `/etc/pf.conf` anchor blocks and `pfctl` rule rendering | `EnsureRootAnchorBlock`, `RenderBaseRules`, `RenderServiceRules` |
| `pkg/netbsd` | `contracts.NetworkBackend` implementation composing `ipam`, `vnet`, `pf` | `Engine`, `NewEngine`, `Preflight`, `ReconcileServices` |
| `pkg/vk` | `virtual-kubelet v1.14.1` provider, Pod/Volume translation, HTTPS streaming mux | `Provider`, `NewMux` (`/containerLogs`, `/exec`, `/attach`, `/portForward`, `/stats/summary`) |
| `pkg/provisioner` | Dynamic `k3freebsd.io/zfs-local` PVC provisioner controller | `Controller`, `DefaultStorageClassName`, `ReconcileOnce` |
| `pkg/wiring` | Single integration point assembling `ServerConfig` -> live Alpha node stack | `StartAlphaNodeStack`, `SelectSnapshotter`, `ReconcileServicesAndDNSOnce` |
| `e2e/alpha` | Cross-track contract tests (`provisioner` + `vk` + `/stats/summary`) | `TestAlphaTrackDProvisionerToVKProviderContract` |

---

## 2. Core Engineering Patterns

### 2.1 The `pkg/execseam.Runner` OS Seam Mandate

No package outside `pkg/execseam` may invoke `os/exec.Command` directly for FreeBSD system utilities (`ocijail`, `zfs`, `zpool`, `rctl`, `ifconfig`, `jexec`, `jail`, `route`, `pfctl`, `kldload`, `kldstat`, `sysctl`, `mount_nullfs`, `umount`, `wg`, `bhyve`). Instead, every OS-facing component accepts an `execseam.Runner`:

- **Production (`OSRunner`):** `execseam.NewOSRunner()` executes real host binaries via `exec.CommandContext`, forwarding `Env`, `Dir`, `Stdin`, `Stdout`, and `Stderr` while returning structured `execseam.Result{Stdout, Stderr, ExitCode}`.
- **Tests (`FakeRunner`):** `execseam.NewFakeRunner()` registers exact command expectations (`On` / `OnFunc`) or dynamic handlers (`SetFallback`), records every invocation in `Calls()`, and fails deterministically with `execseam.ErrUnexpectedCommand` (exit `127`) if an unmocked command runs.

This pattern allows **100% of unit and contract tests** (including ZFS clone sequences, `pfctl -nf` validation, `ocijail` lifecycles, and 6-step rollback paths) to run under `go test -race` on Linux, macOS, or unprivileged FreeBSD without root privileges or kernel modules.

### 2.2 Frozen Cross-Track Contracts & Typed Error Taxonomy

Subsystems communicate exclusively through interfaces and value types in `pkg/contracts`:

- `contracts.RuntimeBackend`: Pod sandbox lifecycle (`Preflight`, `CreatePod`, `DeletePod`, `GetPodStatus`, `ListPods`), streaming (`GetContainerLogs`, `ExecInContainer`, `DialPodPort`), and kubelet metrics (`CollectStats`).
- `contracts.VolumeManager`: Persistent volume lifecycle (`ProvisionPVC`, `DeletePVC`).
- `contracts.NetworkBackend`: VNET & service VIP lifecycle (`Preflight`, `SetupPodNetwork`, `TeardownPodNetwork`, `ReconcileServices`).

All cross-boundary failures wrap `contracts.CodedError` via `contracts.NewError(code, msg, cause)` and are inspected using `contracts.HasCode(err, code)` instead of brittle string matching:

| `ErrorCode` | Constant | Typical Trigger |
| :--- | :--- | :--- |
| `INVALID_SPEC` | `ErrInvalidSpec` | Malformed `PodSandboxSpec`, path traversal in OCI/ConfigMap, invalid socket path |
| `NOT_FOUND` | `ErrNotFound` | Unknown `PodUID`, missing container, closed port inside VNET |
| `ALREADY_EXISTS` | `ErrAlreadyExists` | Duplicate allocation or existing resource conflict |
| `IMAGE_PULL` | `ErrImagePull` | Registry pull/auth/layer fetch failure |
| `PLATFORM_MISMATCH` | `ErrPlatformMismatch` | OCI manifest lacks matching `freebsd/<arch>` image |
| `STORAGE_SETUP` | `ErrStorageSetup` | ZFS dataset/clone/refquota or UFS snapshot failure |
| `NETWORK_SETUP` | `ErrNetworkSetup` | `k3fbsd0`/`k3lo0`/`epair` failure or `pfctl -nf -` syntax rejection |
| `SANDBOX_SPAWN` | `ErrSandboxSpawn` | `ocijail` start failure or PTY console socket failure |
| `RESOURCE_EXHAUSTED` | `ErrResourceExhausted` | IPAM `/24` pool exhaustion or storage capacity limit |
| `PREREQUISITE_MISSING` | `ErrPrerequisite` | Missing kernel setting (`kern.racct.enable != 1`), binary, or nil client |
| `UNSUPPORTED` | `ErrUnsupported` | Unsupported `RuntimeClass` or feature for current milestone |
| `INTERNAL` | `ErrInternal` | Unexpected internal invariant failure |

### 2.3 Cross-OS `CGO_ENABLED=0` Build Pipeline & K8s Payload Shim

`k3freebsd` requires `CGO_ENABLED=0` so every build produces a static binary with zero C library dependencies and cross-compiles cleanly from Linux or macOS:

```bash
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=freebsd GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...
```

Upstream control-plane binaries (`kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `kubectl`, `metrics-server`) are built for FreeBSD by `scripts/build-payload-freebsd.sh`:

- `kine` and `metrics-server` compile directly with `CGO_ENABLED=0 GOOS=freebsd GOARCH=${GOARCH:-amd64}`.
- Upstream `kubernetes` (`pkg/securitycontext`) lacks a `freebsd` build-tagged file in some releases; `scripts/build-payload-freebsd.sh` applies a deterministic shim by copying `pkg/securitycontext/util_darwin.go` to `pkg/securitycontext/util_freebsd.go` before building `./cmd/{kube-apiserver,kube-controller-manager,kube-scheduler,kubectl}`.

### 2.4 Layered Verification Gates

Local validation runs in tiers to conserve remote CI minutes and catch cross-OS breakages immediately:

| Gate Command | Scope | When to Run |
| :--- | :--- | :--- |
| `./scripts/verify.sh quick` (or `unit`) | `gofmt -l .`, `go vet ./...`, 3-target cross-build (`freebsd/amd64`, `freebsd/arm64`, `linux/amd64`), `go test -race -count=1 ./pkg/...` | After every edit or task |
| `./scripts/verify.sh full` | All of `quick` plus `go test -race -count=1 -coverprofile=coverage.out ./...` (includes `cmd/...` and `e2e/...`) and coverage summary | Before every commit / merge |
| `./scripts/build-payload-freebsd.sh` | Cross-compiles `kine`, K8s control-plane binaries, and `metrics-server` to `dist/freebsd-amd64/bin` | When preparing FreeBSD payload artifacts |
| `./scripts/vm-alpha-e2e.sh` | Boots `freebsd-dev` VM, installs `ocijail` + `k9s`, verifies `kern.racct.enable`, creates sparse `k3pool` if on UFS, uploads binaries, runs `k3freebsd doctor` + `k3freebsd server`, verifies `/readyz`, RBAC, OpenAPI, and `k9s info` | After VM boot authorization for M1 Alpha verification |

---

## 3. Step-by-Step Developer Workflow

1. **Locate ownership & contracts:** Identify the target package and confirm whether any interface changes touch `pkg/contracts` (frozen across tracks unless coordinated).
2. **Write a failing test first (TDD):**
   - For OS-interacting packages, construct an `execseam.NewFakeRunner()` and assert exact command names, arguments, stdin payloads, and error rollback sequences.
   - Run the single package test: `go test -race -v ./pkg/<target> -run <TestName>`.
3. **Implement cleanly:**
   - Route all external FreeBSD commands through `execseam.Runner`.
   - Return `contracts.NewError(contracts.Err..., ..., err)` for subsystem failures.
   - Avoid hardcoded user-home or machine-specific paths; resolve repo paths relative to script/repo root or via env overrides.
4. **Run the full local verification gate:**
   ```bash
   ./scripts/verify.sh full
   ```
   Confirm zero unformatted files, clean `go vet`, all 3 `GOOS/GOARCH` builds green, and 100% passing `-race` tests.
5. **Run FreeBSD VM E2E (when runtime/kernel/network behavior changed and VM execution is authorized):**
   ```bash
   ./scripts/vm-alpha-e2e.sh
   ```
6. **Commit cleanly:** Use conventional commits (`feat(scope): ...`, `fix(scope): ...`, `docs: ...`) and keep `docs/CHECKPOINT.md` updated at phase boundaries.
