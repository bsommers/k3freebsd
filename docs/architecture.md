# System Architecture

`k3freebsd` is a single-binary Kubernetes distribution for FreeBSD 14.3 and 15.x written in Go (`CGO_ENABLED=0`). It supervises unmodified upstream Kubernetes control-plane binaries over `kine` (SQLite WAL) and implements a `virtual-kubelet` node agent backed by native FreeBSD `ocijail` VNET jails, ZFS Copy-on-Write storage, `rctl(8)` resource enforcement, and `pf(4)` packet translation.

---

## 1. High-Level Component Architecture

```mermaid
flowchart TD
    CLI["k3freebsd CLI & Daemon (pkg/config, cmd/k3freebsd)"]
    KINE["kine SQLite WAL (:2379)"]
    CP["Supervised K8s Control Plane (pkg/executor)<br/>kube-apiserver (:6444) · controller-manager (:10257) · scheduler (:10259)"]
    DNS["In-Process Cluster DNS (pkg/dns :53)"]
    VK["Virtual-Kubelet Provider + HTTPS Mux (pkg/vk :10250)<br/>/containerLogs · /exec · /attach · /portForward · /stats/summary"]
    PVC["ZFS Local PVC Controller (pkg/provisioner)<br/>k3freebsd.io/zfs-local"]
    RT["Runtime Engine (pkg/runtime)<br/>OCI Puller · ZFS/UFS Snapshotter · ocijail · rctl"]
    NET["FreeBSD Network Engine (pkg/netbsd)<br/>IPAM · k3fbsd0 Bridge + VNET epair · k3lo0 + pfctl"]
    CLIENTS["kubectl · Helm · k9s"]

    CLIENTS <-->|"HTTPS API + SPDY/WS"| CP
    CLI --> KINE --> CP
    CLI --> DNS
    CLI --> VK
    CLI --> PVC
    CP <-->|"TLS :10250"| VK
    VK -->|"contracts.RuntimeBackend"| RT
    PVC -->|"contracts.VolumeManager"| RT
    RT -->|"contracts.NetworkBackend"| NET
    CP -->|"Services / EndpointSlices"| NET
    CP -->|"Services / EndpointSlices"| DNS
```

---

## 2. Subsystem Deep-Dives

### 2.1 CLI, Configuration, Doctor, and Control Plane Supervision

| Package | Responsibility | Key Entrypoints & Types |
| :--- | :--- | :--- |
| `cmd/k3freebsd` | CLI entrypoint (`server`, `status`, `doctor`, `hook net-setup`), signal handling (`SIGINT`/`SIGTERM`), status snapshot (`server.status.json`) | `runCLI`, `runServer`, `runStatus`, `runHook`, `DefaultNodeStarter`, `DefaultNetSetupHook` |
| `pkg/config` | Cluster defaults, CIDR non-overlap validation, route/interface auto-detection via `execseam` | `ServerConfig`, `DefaultServerConfig()`, `ResolveNetworkDefaults()` |
| `pkg/certs` | Idempotent ECDSA P-256 Cluster & Front-Proxy CAs, RSA SA keypair, leaf server/client certs, 4 kubeconfigs, constant-time static token CSV (`tokens.csv`) | `BundlePaths`, `EnsurePKIWithPort()`, `ValidateBootstrapToken()` |
| `pkg/executor` | Exclusive `flock` on `<data-dir>/k3freebsd.lock`, process-group supervision (`Setpgid: true`), TCP readiness polling, reverse-order shutdown | `AcquireWorkDirLock()`, `BuildControlPlaneSpecs()`, `BuildMetricsServerSpec()`, `Supervisor` |
| `pkg/addons` | SHA-256-guarded idempotent rendering/apply of `00-bootstrap.yaml` (`RuntimeClass` `freebsd`/`linux`/`vm`, `zfs-local` `StorageClass`, `kube-dns` Service, `metrics-server` RBAC/APIService/Deployment or native Endpoints) | `RenderBootstrapManifestsWithEndpoint()`, `Reconciler` |
| `pkg/dns` | Pure-Go UDP cluster DNS server handling `.svc.<domain>.`, headless wildcard/dashed-IP `A`/`AAAA`, `SRV`, `.pod.<domain>.`, `.in-addr.arpa.` PTR, and upstream forwarding | `Resolver`, `ServiceRecord`, `ServePacket()`, `ListenAndServe()` |
| `pkg/doctor` | Host readiness checks (`kern.racct.enable == 1`, `ocijail --version`, `pfctl -si` enabled) with remediation hints | `RunChecks()`, `AllPassed()` |

**Control-Plane Defaults & Ports (`pkg/config`, `pkg/executor`):**
- Persistent root: `/var/db/k3freebsd`; volatile runtime root: `/var/run/k3freebsd`; payload binaries: `/usr/local/libexec/k3freebsd/bin`.
- `kine`: `127.0.0.1:2379` backed by `sqlite://<data-dir>/db/state.db?_journal=WAL&_busy_timeout=30000`.
- `kube-apiserver`: `0.0.0.0:6444` with `--authorization-mode=Node,RBAC`, `--enable-admission-plugins=NodeRestriction`, `--service-cluster-ip-range=10.43.0.0/16`.
- `kube-controller-manager` (`127.0.0.1:10257`) disables `persistentvolume-attach-detach-controller` and `node-ipam-controller` because `pkg/provisioner` and `pkg/netbsd/ipam` own local volumes and node pod CIDRs.
- `kube-scheduler` (`127.0.0.1:10259`) runs with `--leader-elect=false`.

### 2.2 Virtual-Kubelet Provider, Streaming Mux, and Local ZFS PVC Controller

| Package | Responsibility | Key Types & Routes |
| :--- | :--- | :--- |
| `pkg/vk` | Bridges `virtual-kubelet v1.14.1` (`PodLifecycleHandler`, `PodNotifier`, `NodeProvider`) to `contracts.RuntimeBackend`; translates `corev1.Pod` specs, resolves ConfigMaps/Secrets/DownwardAPI/Projected/PVCs/PullSecrets, and serves Kubelet `:10250` HTTP(S) routes | `Provider`, `TranslatePod()`, `NewK8sVolumeResolver()`, `ResolvePullSecrets()`, `BuildStatsSummaryStruct()`, `NewMux()` |
| `pkg/provisioner` | Reconciles `Pending` PVCs targeting `k3freebsd.io/zfs-local` (supports `WaitForFirstConsumer` via `selected-node` annotation), creates node-pinned `Local` PVs (`pvc-<uid>`), and reclaims `Released` `Delete` PVs | `Controller`, `ProvisionClaim()`, `BuildLocalPV()`, `ReleasePV()` |
| `pkg/wiring` | Wires the M1 alpha node stack inside `k3freebsd server`: snapshotter selection (`auto`/`zfs`/`ufs`), `k3lo0` `ClusterDNS` VIP alias, `dns.Resolver`, `vk.Provider` TLS `:10250` server, `NodeController` with Leases, `PodController`, `provisioner.Controller`, and 2s `ReconcileServicesAndDNSOnce` loop | `StartAlphaNodeStack()`, `SelectSnapshotter()`, `ReconcileServicesAndDNSOnce()`, `RunNetSetupHook()` |

The `:10250` HTTPS server (`vk.Provider.NewMux()`) delegates via `vkapi.AttachPodRoutes` to expose:
- `/containerLogs`: reads per-container logs with `TailLines` support.
- `/exec` and `/attach`: delegates to `RunInContainer` / `AttachToContainer` with bidirectional `stdin`/`stdout`/`stderr` and `TerminalSize` resize channels.
- `/portForward`: dials the pod's `VNET` IP:port via `RuntimeBackend.DialPodPort` and copies streams bidirectionally.
- `/stats/summary`: collects live `rctl` CPU/memory stats and ZFS/UFS rootfs usage into `statsv1alpha1.Summary` for `metrics-server` and `k9s`.

### 2.3 Runtime Engine (`pkg/oci`, `pkg/storage`, `pkg/rctl`, `pkg/ocijail`, `pkg/runtime`)

```mermaid
flowchart LR
    PULL["pkg/oci.RegistryPuller<br/>Multi-arch manifest + ChainIDs"] --> SNAP["pkg/storage.Snapshotter<br/>ZFS ChainID @ro -> clone + refquota<br/>(or sparse zpool.img / UFS fallback)"]
    SNAP --> VOL["pkg/runtime.materializePodVolumes<br/>EmptyDir · ProjectedRO · ZFSLocalPVC"]
    VOL --> OCI["pkg/ocijail.BuildBundleConfig<br/>config.json + annotations + ConsoleListener"]
    OCI --> JAIL["ocijail create -> net-setup -> rctl -> ocijail start"]
```

- **OCI Image Pull & Safe Extraction (`pkg/oci`):** `RegistryPuller.Pull` queries `go-containerregistry` for the matching OS/arch (`freebsd` for `RuntimeClassFreeBSD`, `linux` for `linux`/`vm`), validates platform metadata, and computes OCI **`ChainID`** digests (`sha256(parentChainID + " " + diffID)`). `ApplyLayerTar` extracts layers while enforcing `.wh.<name>` and `.wh..wh..opq` whiteouts and rejecting `..` traversals, intermediate symlinks, escaping symlinks, and escaping hardlinks.
- **ZFS CoW Snapshotter & UFS Fallback (`pkg/storage`, ADR-04):** `ZFSSnapshotter` auto-bootstraps a 16 GiB sparse file-backed pool (`<data-dir>/zpool.img`) if the configured pool (`k3pool/k3freebsd` by default) is absent. Each image layer is materialized under `<pool>/layers/<shortChainID>@ro` and cloned down the chain; each container gets `<pool>/containers/<ctrID>` with `zfs set refquota=<ephemeralLimitBytes>`. `UFSSnapshotter` provides directory-tree fallback when `--storage-driver=ufs` or ZFS is unavailable.
- **Resource Limits & Telemetry (`pkg/rctl`):** `Manager` verifies `kern.racct.enable=1`, applies `jail:<id>:pcpu:deny`, `memoryuse:deny`, and `maxproc:deny`, and parses `rctl -u` (`cputime`, `pcpu`, `memoryuse`) into `contracts.ContainerStats`.
- **OCI Jail Config & PTY Console (`pkg/ocijail`):** `BuildBundleConfig` sets `org.freebsd.jail.vnet: "new"` (for container 0 unless `hostNetwork`), `org.freebsd.parentJail` (for sidecars/subsequent containers), `devfs` (`ruleset=4`), `fdescfs`, `tmpfs`, `nullfs` mounts, and optional `linprocfs`/`linsysfs`. `StartConsoleListener` creates `/tmp/k3f-<8hex>.sock` (22 bytes, well under FreeBSD's 104-byte `SUNPATHLEN`) to receive the PTY master FD via `SCM_RIGHTS`.
- **6-Step Panic-Safe VNET Teardown (`pkg/runtime.teardownRecord`, ADR-03):**
  1. `ocijail kill <id> KILL` in reverse container order.
  2. `NetworkBackend.TeardownPodNetwork` (destroy host `epair` `veth_<uid8>` and release IPAM).
  3. `ocijail delete --force <id>` (destroys jail and unmounts `nullfs`/`devfs`).
  4. `rctl -r jail:<id>:`.
  5. `Snapshotter.DestroyRootfs` (`zfs unmount -f` + `zfs destroy -rf`).
  6. `os.RemoveAll(podDir)`.

### 2.4 FreeBSD Network Engine (`pkg/netbsd/*`)

- **Crash-Safe IPAM (`pkg/netbsd/ipam`):** Allocates IPv4 addresses from `NodePodCIDR` (default `10.42.0.0/24`, gateway `10.42.0.1`), persisting `podUID -> IP` mappings via atomic write-and-rename to `<data-dir>/net/ipam.json`.
- **VNET & Host Interfaces (`pkg/netbsd/vnet`):** Loads `if_bridge`, `if_epair`, and `pf` kernel modules; sets `net.inet.ip.forwarding=1`, `net.link.bridge.pfil_member=1`, `net.link.bridge.pfil_bridge=0`, and `net.pf.filter_local=1`; creates `k3fbsd0` bridge and `k3lo0` cloned loopback (`ifconfig lo create name k3lo0`). Per pod, creates an `epair`, renames host side to `veth_<alnum8>`, attaches to `k3fbsd0`, moves peer into the jail (`vnet <jail>`), renames to `eth0`, configures `lo0` + `eth0` IP, and adds default route `0.0.0.0/0 -> gwIP`.
- **`k3lo0` Host->ClusterIP Translation (`ADR-01`):** Because FreeBSD `pf` evaluates `PF_RULESET_RDR` only on `PF_IN` (and hosts commonly set `set skip on lo0`), `SyncLoopbackVIPs` binds active `ClusterIP/32` addresses onto `k3lo0`. Host traffic to a `ClusterIP` enters `PF_IN` on `k3lo0`, matches `rdr`, and gets source-rewritten by `nat on k3fbsd0 inet from (k3lo0) to <ClusterPodCIDR> -> (k3fbsd0)`.
- **Pure `rdr` + Filter Anchors (`pkg/netbsd/pf`, `ADR-02`):** `EnsureRootAnchorBlock` idempotently inserts `nat-anchor "k3freebsd/*"`, `rdr-anchor "k3freebsd/*"`, and `anchor "k3freebsd/*"` into `/etc/pf.conf`. `RenderBaseRules` programs hairpin NAT (`k3fbsd0` -> `k3fbsd0`), `k3lo0` source NAT, and external egress masquerade into `k3freebsd/base`. `RenderServiceRules` programs `ClusterIP` and `NodePort` `rdr` rules (`round-robin`, optional `sticky-address`) plus explicit `pass` rules (never `rdr pass`) into `k3freebsd/services`, validated with `pfctl -nf -` before loading.

### 2.5 Contracts & OS Seam (`pkg/contracts`, `pkg/execseam`)

- **`pkg/contracts`:** Defines frozen interfaces (`RuntimeBackend`, `VolumeManager`, `NetworkBackend`), canonical models (`PodSandboxSpec`, `PodSandboxStatus`, `ServicePortRule`, `MeshPeerSpec`, `NodeStats`), and typed `CodedError` (`ErrInvalidSpec`, `ErrNotFound`, `ErrAlreadyExists`, `ErrImagePull`, `ErrPlatformMismatch`, `ErrStorageSetup`, `ErrNetworkSetup`, `ErrSandboxSpawn`, `ErrResourceExhausted`, `ErrPrerequisite`, `ErrUnsupported`, `ErrInternal`).
- **`pkg/execseam`:** Abstracts OS process execution behind `Runner` (`OSRunner` for production, `FakeRunner` for deterministic exact-argument/stdin mock verification on Linux and FreeBSD without privileges).

---

## 3. Pod Lifecycle Sequence

```mermaid
sequenceDiagram
    participant API as kube-apiserver
    participant VK as pkg/vk.Provider
    participant RT as pkg/runtime.Backend
    participant OCI as pkg/oci + pkg/storage
    participant NET as pkg/netbsd.Engine
    participant JAIL as ocijail + rctl

    API->>VK: Watch Pod Event (CreatePod)
    VK->>VK: TranslatePod + Resolve Volumes & PullSecrets
    VK->>RT: CreatePod(PodSandboxSpec)
    RT->>OCI: Pull(image) + MaterializeRootfs(ChainID, refquota)
    RT->>JAIL: ocijail create --bundle config.json (vnet=new)
    RT->>NET: SetupPodNetwork(podUID, ctrID)
    NET->>NET: IPAM Allocate + epair + k3fbsd0 + jexec eth0
    RT->>JAIL: rctl -a (pcpu, memoryuse, maxproc)
    RT->>JAIL: ocijail start ctrID
    RT-->>VK: PodSandboxStatus (Running, PodIP)
    VK-->>API: Update PodStatus + NotifyPods
```

---

## 4. `k9s` Compatibility & M2 Roadmap

### 4.1 `k9s` Compatibility Contract

`k3freebsd` satisfies all `k9s` API and streaming requirements via unmodified `kube-apiserver`, `metrics-server`, and `pkg/vk`:
- **Dynamic Informers & RBAC:** Standard `/api`, `/apis`, chunked `watch=true`, and `SelfSubjectAccessReview`.
- **Logs, Exec, Attach, PortForward (`:l`, `:s`, `:a`, `:pf`):** Served over TLS `:10250` by `vk.Provider.NewMux()`.
- **Pulses & Node/Pod Metrics (`:pulses`, `top`):** `vk.Provider.GetStatsSummary` returns `statsv1alpha1.Summary` populated from `rctl -u` and `zfs get referenced,refquota`.
- **OS Labels:** `ConfigureNode` publishes `kubernetes.io/os=freebsd`, `ContainerRuntimeVersion: ocijail://0.7.0`, and `KubeletVersion: v1.36.1-k3freebsd`.

### 4.2 M2 Roadmap (`Multi-Node & Multi-Runtime MVP`)

Planned M2 extensions build cleanly atop the M1 interfaces without altering `pkg/contracts`:
1. **`agent` Join & `if_wg(4)` Mesh (`MeshPeer` CRD):** Multi-node `k3freebsd agent --server --token` join flow using `if_wg` (`k3wg0`) encrypted pod routing (`contracts.MeshPeerSpec`).
2. **Per-Pod `pf` `NetworkPolicy`, `HelmChart` CRD & `rc.d`:** Ingress/egress `pf` rules evaluated per `epair` (`out on epairXa` / `in on epairXa` enabled by ADR-02), embedded Helm controller, and `/usr/local/etc/rc.d/k3freebsd` service management.
3. **Multi-`RuntimeClass` Execution (`linux` & `vm`):** Full `Linuxulator` (`linux64.ko`) conformance testing and `bhyve` UEFI Unified Kernel Image (UKI) micro-VMs multiplexed over `virtio-console` HTTP/2 gRPC (`guest/v1`).
