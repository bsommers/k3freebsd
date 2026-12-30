# User Guide

`k3freebsd` runs standard Kubernetes manifests, `kubectl` workflows, Helm charts, and `k9s` directly on FreeBSD 14.3 / 15.x by translating Kubernetes resources onto native FreeBSD kernel primitives.

---

## How Kubernetes Abstractions Map to FreeBSD

| Kubernetes Resource | FreeBSD Primitive | Implementation Details |
| :--- | :--- | :--- |
| **Pod** | VNET Jail + `epair` | Primary container creates a jail with `org.freebsd.jail.vnet="new"`; sidecar/subsequent containers join via `org.freebsd.parentJail`. Host `veth_<8chars>` attaches to bridge `k3fbsd0` (`10.42.0.1/24`); jail side is renamed `eth0` with `lo0` (`127.0.0.1/8`) and default route `10.42.0.1`. |
| **Container** | `ocijail` + ZFS `ChainID` + `rctl` | OCI layers are unpacked into ZFS datasets keyed by `ChainID`, snapshotted `@ro`, and cloned into `<pool>/containers/<ctrID>`. CPU (`pcpu`), memory (`memoryuse`), and process (`maxproc`) limits are enforced with `rctl(8)`. |
| **ConfigMap / Secret** | `mount_nullfs -o ro` | Files are materialized under `/var/run/k3freebsd/pods/<uid>/` (secrets with `0400` permissions) and bind-mounted read-only into the container jail via `nullfs`. |
| **EmptyDir / HostPath** | Directory / `nullfs` | `EmptyDir` uses a pod-scoped directory under `/var/run/k3freebsd/pods/<uid>/`; `HostPath` mounts the specified host path into the jail. |
| **PersistentVolumeClaim** | ZFS Dataset (`refquota`) | Dynamic `StorageClass` `zfs-local` (`provisioner: k3freebsd.io/zfs-local`, `WaitForFirstConsumer`) creates `<pool>/pvcs/<pvc-uid>` with `refquota=<capacity>` and binds a node-pinned local `PersistentVolume`. |
| **Service (`ClusterIP` / `NodePort`)** | `pf(4)` `rdr` + `k3lo0` VIPs | Active `ClusterIP/32` addresses are bound on cloned loopback `k3lo0` (bypassing `set skip on lo0`). `pfctl` loads `rdr` + `pass` rules into anchor `k3freebsd/services`, while `k3freebsd/base` provides hairpin NAT, `k3lo0` source NAT, and external masquerade. |
| **Cluster DNS (`kube-dns`)** | In-process UDP/TCP `:53` | Listens on `10.43.0.10:53` (bound to `k3lo0`), answers `A`/`AAAA`/`SRV`/`PTR` queries for `*.svc.cluster.local` and headless pods, and forwards external names upstream (`1.1.1.1:53`). |
| **Metrics (`top` / Pulses)** | `rctl -u` + `zfs get` | Virtual-Kubelet exposes `/stats/summary` (`stats/v1alpha1`) from `rctl -u jail:<id>:` (`cputime`, `pcpu`, `memoryuse`) and `zfs get -Hp -o value referenced,refquota`. |

---

## `RuntimeClass` Support

`k3freebsd` pre-provisions three `RuntimeClass` objects in its bootstrap manifests (`00-bootstrap.yaml`):

| `runtimeClassName` | Status | OS / Arch Target | Execution Mechanism |
| :--- | :--- | :--- | :--- |
| **`freebsd`** (default) | **Available (M1)** | `freebsd/amd64`, `freebsd/arm64` | Native FreeBSD VNET jail via `ocijail` with `devfs`, `fdescfs`, `tmpfs`, and `nullfs` mounts. |
| **`linux`** | **Planned (M2)** | `linux/amd64`, `linux/arm64` | FreeBSD Linuxulator ABI (`linux64.ko`) VNET jail with `linprocfs`, `linsysfs`, and `/dev/shm` `tmpfs` (OCI bundle flags `linprocfs`/`linsysfs` are already wired in `pkg/ocijail`). |
| **`vm`** | **Planned (M2)** | `linux/amd64` | `bhyve(8)` UEFI Unified Kernel Image micro-VM communicating over `virtio-console` HTTP/2 gRPC. |

> **Note:** In M1, pods specifying `runtimeClassName: freebsd` (or omitting `runtimeClassName`) pull FreeBSD OCI images matching the host architecture (`freebsd/amd64` or `freebsd/arm64`). If an image lacks a matching FreeBSD manifest, `k3freebsd` reports an `ErrPlatformMismatch` event rather than failing silently.

---

## Storage Behavior (`zfs-local` and UFS Fallback)

### Ephemeral Storage & Image Layers
- **ZFS mode (default):** Stacked OCI layers are keyed by `sha256` `ChainID` under `<pool>/layers/<chainID>` and frozen with `@ro` snapshots. Each container rootfs is a zero-copy `zfs clone` at `<pool>/containers/<ctrID>`. Setting `resources.limits.ephemeral-storage` applies a ZFS `refquota` on the container dataset.
- **UFS mode (`--storage-driver=ufs` or automatic fallback):** When ZFS is unavailable, layers and containers are unpacked as directories under `/var/db/k3freebsd/ufs/{layers,containers,pvcs}` and disk usage is calculated via directory walk.

### Dynamic PVCs
The default `StorageClass` `zfs-local` uses `volumeBindingMode: WaitForFirstConsumer` and `reclaimPolicy: Delete`. When a Pod referencing a `Pending` PVC is scheduled to the node:
1. The provisioner creates `<pool>/pvcs/<pvc-uid>` with `refquota` equal to the requested capacity.
2. A local `PersistentVolume` (`pvc-<pvc-uid>`) with `nodeAffinity` pinned to the node is bound to the PVC.
3. The dataset is mounted into the Pod's jail via `nullfs`.
4. Deleting the PVC triggers `zfs unmount -f` and `zfs destroy -rf` once released.

---

## Networking, Services & DNS

- **Pod IPAM:** Pod IPv4 addresses are allocated from `--node-pod-cidr` (default `10.42.0.0/24`, reserving `.1` for the `k3fbsd0` bridge gateway) and persisted crash-safely in `/var/db/k3freebsd/net/ipam.json`.
- **Pod-to-Pod & Egress:** All pods share the `k3fbsd0` bridge (MTU `1420`) and masquerade outbound traffic through the host's default-route interface via `pf` NAT rules in `k3freebsd/base`.
- **ClusterIP & NodePort:** Every Service with at least one `Ready` endpoint receives a `ClusterIP/32` alias on `k3lo0` and round-robin `rdr` + `pass` rules in `k3freebsd/services`. `SessionAffinity: ClientIP` enables `sticky-address` in `pf`.
- **Hairpin NAT:** A Pod connecting to a `ClusterIP` backed by itself or another local Pod is rewritten by the `k3fbsd0` hairpin `nat` rule so return traffic routes through `pf` state tracking.
- **Pod DNS:** Each container's `/etc/resolv.conf` is populated with `nameserver 10.43.0.10` (`--cluster-dns`) and standard Kubernetes search domains (`<ns>.svc.cluster.local`, `svc.cluster.local`, `cluster.local`).

---

## Interactive `k9s` & `kubectl` Workflow

`k3freebsd` implements the Kubelet HTTPS API on port `10250` using `virtual-kubelet`, supporting full interactive tooling:

1. **Cluster Launch:**
   ```sh
   export KUBECONFIG=/var/db/k3freebsd/k3freebsd.kubeconfig
   k9s
   ```
2. **Supported `k9s` Views & Actions:**
   - **Pods (`:pods`):** Live status, Pod IP, Node, restarts, and condition transitions.
   - **Logs (`l`):** Streams container stdout/stderr from `/containerLogs` (with `Follow`, `TailLines`, and `Timestamps`).
   - **Shell (`s`):** Attaches an interactive PTY (`TIOCSWINSZ` resize supported via short `/tmp/k3f-*.sock` `SCM_RIGHTS` console sockets) over `/exec`.
   - **Port Forward (`Shift-F`):** Opens SPDY/WebSocket streams through `/portForward` directly to the Pod's VNET IP.
   - **Services & PVCs (`:svc`, `:pvc`):** Inspects `ClusterIP`, `NodePort`, `EndpointSlice`, and bound `zfs-local` volumes.
   - **Resource Metrics (`:pulses`, `kubectl top`):** Reads node and container CPU/memory/ephemeral usage from `/stats/summary`.
