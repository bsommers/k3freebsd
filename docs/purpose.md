# Purpose, Motivation, and Threat Model

## 1. Problem Statement & Motivation

FreeBSD 14.3 and 15.x ship a complete, production-hardened set of kernel container and virtualization primitives:

| FreeBSD Primitive | Role in Container & Cluster Isolation |
| :--- | :--- |
| `jail(2)` + `ocijail` | Process, PID, filesystem root, and privilege isolation |
| `VNET` (`if_bridge` + `if_epair`) | Per-pod virtualized kernel network stack, routing table, and loopback |
| `ZFS` (`@ro` snapshots + `clone` + `refquota`) | Instant Copy-on-Write (CoW) image layers and quota-bounded persistent volumes |
| `RACCT/RCTL` (`rctl(8)`) | Kernel-enforced CPU (`pcpu`), memory (`memoryuse`), and process (`maxproc`) limits and telemetry |
| `pf(4)` (`pfctl(8)`) | Kernel packet translation (`nat-anchor`, `rdr-anchor`) and packet filtering (`anchor`) |
| `nullfs`, `devfs`, `fdescfs`, `tmpfs` | Read-only ConfigMap/Secret mounts, writable `EmptyDir`, and safe device trees |
| `Linuxulator` (`linux64.ko`) | Zero-VM Linux ABI execution (`linprocfs`, `linsysfs`) for compatible Linux binaries |
| `bhyve(8)` | Hardware-virtualized micro-VMs for full Linux kernel isolation |

Despite these capabilities, FreeBSD lacked a **turnkey, single-binary Kubernetes distribution** compatible with standard Kubernetes clients (`kubectl`, Helm, and `k9s`):

- Existing native FreeBSD multi-host jail orchestrators (**Pot + Nomad**, **AppJail + Overlord**, **BastilleBSD**, **CBSD**, **Kleene**) provide strong jail lifecycle and ZFS tooling, but none expose the Kubernetes API (`/api`, `/apis`, watches, `SelfSubjectAccessReview`, SPDY/WebSocket `exec`/`attach`/`portforward`, or `metrics.k8s.io/v1beta1`).
- **Podman + `ocijail`** supports local `podman kube play` YAML execution on a single FreeBSD host, without an API server, cluster scheduler, or `k9s` compatibility.
- Experimental out-of-tree Kubernetes forks (`dfr/kubernetes` + `dfr/cri-o`) require compiling modified upstream monorepos and running external `etcd` and manual multi-repo bootstrapping rather than a single-command `k3freebsd server` experience.

`k3freebsd` closes this gap by combining an unmodified upstream Kubernetes control plane over pure-Go `kine` (SQLite WAL) with a `virtual-kubelet` node agent wired directly to FreeBSD's native kernel primitives.

---

## 2. Architectural Trade-Offs

### 2.1 Non-Forking Control Plane + `kine` + `virtual-kubelet` vs. Out-of-Tree Kubernetes Forks

Upstream `k3s` embeds a forked `kubernetes/kubernetes` monorepo carrying dozens of `go.mod` replacements and relies on Linux-specific `kubelet` internals (`cgroups`, `cadvisor`, `/proc`, `/sys`, `mount-utils`, `nsenter`). Maintaining an out-of-tree `kubelet` fork on FreeBSD creates continuous rebase debt on every quarterly Kubernetes minor release.

`k3freebsd` avoids forking Kubernetes entirely:

- **Supervised Upstream Binaries (`pkg/executor`):** Launches unmodified FreeBSD-compiled `kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, and optional `metrics-server` binaries as supervised process groups (`Setpgid: true`) with TCP readiness gates and reverse-order shutdown.
- **Pure-Go State Store (`kine`):** Replaces operational `etcd` management with SQLite WAL (`state.db`) via `kine` on `127.0.0.1:2379`.
- **Virtual-Kubelet Node Agent (`pkg/vk`):** Implements `node.PodLifecycleHandler`, `node.PodNotifier`, `node.NodeProvider`, and the `:10250` Kubelet HTTPS mux (`/containerLogs`, `/exec`, `/attach`, `/portForward`, `/stats/summary`) against clean `contracts.RuntimeBackend` and `contracts.NetworkBackend` interfaces.
- **Cross-Compile Determinism (`pkg/execseam`):** All FreeBSD utility invocations (`ocijail`, `zfs`, `zpool`, `rctl`, `ifconfig`, `jexec`, `route`, `pfctl`, `kldload`, `sysctl`) pass through `execseam.Runner`, enabling `CGO_ENABLED=0` cross-compilation (`freebsd/amd64`, `freebsd/arm64`, `linux/amd64`) and deterministic host unit/contract tests without root privileges.

**Trade-off:** Because `virtual-kubelet` emulates Kubelet rather than running the upstream Linux `kubelet` daemon, edge Linux-only DaemonSet and host-namespace assumptions are not supported; in exchange, upgrades track upstream Kubernetes binaries without source patches.

### 2.2 How FreeBSD Improves on macOS `k3sm`

`k3freebsd` adopts the control-plane split pioneered by `k3sm`, while replacing every macOS XNU/SIP workaround with genuine OS isolation:

| Dimension | macOS `k3sm` Compromise | `k3freebsd` Native Primitive |
| :--- | :--- | :--- |
| Process / FS Sandbox | Seatbelt SBPL profiles; no `chroot` | Full `jail(2)` rootfs via `ocijail` + `devfs`/`fdescfs` |
| Network Isolation | Shared host `lo0` `/32` IP aliases + userspace proxy | Dedicated per-pod `VNET` stack + `epair` on `k3fbsd0` bridge + kernel `pf(4)` NAT/RDR |
| DNS Resolution | `DYLD` `getaddrinfo` dylib interposition | Standard per-jail `/etc/resolv.conf` pointing to `ClusterDNS` (`10.43.0.10`) |
| CPU & RAM Enforcement | Userspace memory polling; no hard CPU cap | Kernel `RACCT/RCTL` (`pcpu`, `memoryuse`, `maxproc`) |
| Storage CoW & Quotas | APFS `clonefile` without per-dataset `refquota` | ZFS `ChainID` `@ro` snapshots, `zfs clone`, and `refquota` limits |
| Cross-Node Mesh (M2) | Userspace `wireguard-go` over `utun` | In-kernel `if_wg(4)` (`k3wg0`) |

### 2.3 Why OpenBSD Is Out of Scope for Native OCI Pods

OpenBSD intentionally omits OS-level container primitives: it provides no `jail(2)`, no Linux-style namespaces or cgroups, no `nullfs` bind mounts, no ZFS, and no Linux ABI compatibility layer (`compat_linux`). On OpenBSD 8.0+ (which adds Guest SMP up to 64 vCPUs in `vmm(4)`/`vmd(8)`), running Linux `k3s` worker VMs inside `vmd(8)` fronted by `pf(4)`, `relayd(8)`, and `bgpd(8)` is the appropriate architecture rather than emulating native OCI pods.

### 2.4 When to Use `k3freebsd` vs. `bhyve` Linux VMs

- **Choose `k3freebsd`** when running native FreeBSD workloads (`freebsd/*` OCI images), ZFS-backed appliances or local storage services (`k3freebsd.io/zfs-local`), zero-VM jail isolation, or mixed `freebsd` + `linux` (`Linuxulator`) + `vm` (`bhyve`) `RuntimeClass` pods managed through `kubectl`, Helm, and `k9s`.
- **Choose dedicated `bhyve` Linux VMs (e.g., Talos Linux or Linux `k3s`)** when 100% CNCF conformance is required for unmodified Linux Helm charts that depend on Linux-only kernel subsystems (`eBPF`, `io_uring`, `netlink`, `cgroups` v2) and a small per-host VM memory footprint is acceptable.

---

## 3. Threat Model & Security Boundaries

### 3.1 Trust Boundaries & Mitigations

| Attack Surface / Risk | Mitigation & Implementation | Package / Mechanism |
| :--- | :--- | :--- |
| **Cross-Pod Network Spoofing / Sniffing** | Every non-`hostNetwork` pod receives an isolated kernel `VNET` stack (`org.freebsd.jail.vnet: "new"`), dedicated `epair` interface (`veth_<uid8>` <-> `eth0`), and `k3fbsd0` bridge attachment with `pfil_member=1`, `pfil_bridge=0` so `pf` inspects member ports. | [pkg/netbsd/vnet/manager.go](../pkg/netbsd/vnet/manager.go), [pkg/ocijail/config.go](../pkg/ocijail/config.go) |
| **Host vs. Pod `pf` Rule Clobbering** | `EnsureRootAnchorBlock` never overwrites existing `/etc/pf.conf` policy; it inserts bounded `# BEGIN k3freebsd-*` / `# END k3freebsd-*` markers delegating only `k3freebsd/*` anchors (`nat-anchor`, `rdr-anchor`, `anchor`). All generated rules pass `pfctl -nf -` validation before loading. | [pkg/netbsd/pf/compiler.go](../pkg/netbsd/pf/compiler.go), [pkg/netbsd/engine.go](../pkg/netbsd/engine.go) |
| **NetworkPolicy Bypass via `rdr pass`** | Service VIP translation uses pure `rdr` rules paired with explicit `pass` rules (never `rdr pass`), preserving filter anchor evaluation for per-`epair` `NetworkPolicy` enforcement (ADR-02). | [pkg/netbsd/pf/compiler.go](../pkg/netbsd/pf/compiler.go) |
| **Container Filesystem Escape / Resource Exhaustion** | Containers run over ZFS `ChainID` `@ro` layer snapshots cloned per container with ZFS `refquota` enforcing `ephemeral-storage` and PVC caps. `devfs` uses restricted `ruleset=4`; ConfigMaps, Secrets, and DownwardAPI mount read-only (`ro`) via `nullfs` with validated `subPath` boundaries. | [pkg/storage/zfs.go](../pkg/storage/zfs.go), [pkg/ocijail/config.go](../pkg/ocijail/config.go), [pkg/runtime/backend.go](../pkg/runtime/backend.go) |
| **Malicious OCI Image Tar Extraction** | `ApplyLayerTar` rejects `..` traversal, backslash/root escapes, writes traversing existing symlinks (`ensureNoSymlinkPrefix`), absolute or escaping symlink targets (`validateSymlinkTarget`), escaping hardlinks, and malformed whiteouts (`.wh.*`, `.wh..wh..opq`). | [pkg/oci/extract.go](../pkg/oci/extract.go) |
| **Host CPU / RAM / Fork-Bomb Exhaustion** | `pkg/rctl` translates pod limits into kernel `jail:<id>:pcpu:deny`, `memoryuse:deny`, and `maxproc:deny` rules (requiring `kern.racct.enable=1`), rolling back partial rules on failure. | [pkg/rctl/rctl.go](../pkg/rctl/rctl.go) |
| **Control-Plane & Kubelet Authentication** | `pkg/certs` generates dedicated Cluster and Front-Proxy ECDSA P-256 CAs, RSA ServiceAccount signing keys, leaf server/client certs, kubeconfigs, and a 32-byte random static token (`tokens.csv`) validated in constant time (`subtle.ConstantTimeCompare`). `kube-apiserver` enforces `--authorization-mode=Node,RBAC` and `--enable-admission-plugins=NodeRestriction`. Kubelet `:10250` runs TLS 1.2+. | [pkg/certs/pki.go](../pkg/certs/pki.go), [pkg/executor/command_builder.go](../pkg/executor/command_builder.go) |
| **Concurrent State Corruption** | `AcquireWorkDirLock` holds a non-blocking exclusive `flock(LOCK_EX\|LOCK_NB)` on `<data-dir>/k3freebsd.lock`. IPAM persists allocations via atomic temp-file write + `os.Rename`. | [pkg/executor/lock.go](../pkg/executor/lock.go), [pkg/netbsd/ipam/allocator.go](../pkg/netbsd/ipam/allocator.go) |
| **FreeBSD VNET Kernel Panic / Interface Leak on Teardown** | `teardownRecord` strictly sequences teardown (ADR-03): (1) kill jailed processes, (2) destroy host `epair` + release IPAM, (3) `ocijail delete --force`, (4) remove `rctl` rules, (5) unmount and destroy ZFS/UFS rootfs clone, (6) remove pod runtime directory. | [pkg/runtime/backend.go](../pkg/runtime/backend.go) |

### 3.2 Remaining Security & Operational Caveats

- **Privileged Daemon Boundary:** `k3freebsd server` requires root privileges on FreeBSD to create jails, `VNET` interfaces, `pf` anchors, `rctl` limits, and ZFS datasets.
- **Kubelet Serving Verification:** In M1 alpha, `metrics-server` connects to the node `/stats/summary` endpoint with `--kubelet-insecure-tls` and `APIService` sets `insecureSkipTLSVerify: true`; `kube-apiserver` authenticates to Kubelet via `apiserver-kubelet-client.crt`.
- **Single-Node Alpha Scope:** Multi-node encrypted overlay (`if_wg`), per-pod `pf` `NetworkPolicy` isolation, and hardware-virtualized `bhyve` guest isolation belong to M2.
