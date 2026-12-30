# k3freebsd

**Single-binary Kubernetes distribution for FreeBSD 14.3 / 15.x.**

`k3freebsd` supervises an unmodified upstream Kubernetes control plane over pure-Go `kine` (SQLite WAL) and schedules native FreeBSD VNET jails via `ocijail`, ZFS copy-on-write `refquota` datasets, `rctl(8)` resource limits, and `pf(4)` anchor-scoped NAT/translation—with full `kubectl`, Helm, and `k9s` compatibility.

---

## Core Features & Milestone Matrix

| Capability | **M1: Working Alpha (Current)** | **M2: Multi-Node & Multi-Runtime MVP (Roadmap)** |
| :--- | :--- | :--- |
| **Topology** | Single-node `k3freebsd server` | Multi-node `server` + `agent` join (`--server`, `--token`) + `rc.d` service |
| **Control Plane** | Supervised `kine` (SQLite WAL), `kube-apiserver`, `kube-controller-manager`, `kube-scheduler` | Node certificate rotation, `HelmChart` CRD controller |
| **Workloads (`RuntimeClass`)** | `freebsd` (native FreeBSD VNET jails via `ocijail`) | + `linux` (Linuxulator `linux64.ko` jails) + `vm` (`bhyve` UEFI micro-VMs over `virtio-console` gRPC) |
| **Storage** | ZFS `ChainID` `@ro` layer snapshots + `zfs clone` + `refquota`; sparse `zpool.img` auto-bootstrap or UFS fallback (`--storage-driver=ufs`); `nullfs -o ro` ConfigMap/Secret; `k3freebsd.io/zfs-local` dynamic PVC | ZFS PVC snapshot/restore CLI + image GC (`PruneImages`) |
| **Networking** | VNET `k3fbsd0` bridge + `epair`, `pf` egress SNAT, `ClusterIP` (`k3lo0` loopback clone + `pf` `rdr`), `NodePort`, hairpin NAT, in-process `kube-dns` | Encrypted `if_wg(4)` (`k3wg0`) pod mesh (`MeshPeer` CRD) + per-pod `pf` `NetworkPolicy` |
| **Observability & CLI** | Full `kubectl` & `k9s` support (`/stats/summary`, `/containerLogs`, `/exec` TTY resize, `/portForward`, RBAC), `k3freebsd doctor`, `k3freebsd status` | Multi-node metrics & mesh diagnostics |

---

## Architecture Preview

```text
  kubectl / Helm / k9s
          │  HTTPS :6444 (API + SPDY/WebSocket)
          ▼
┌─────────────────────────────────────────────────────────────────────────┐
│ k3freebsd server                                                        │
│                                                                         │
│  ┌──────────────────────────────┐   ┌────────────────────────────────┐  │
│  │ Supervised Control Plane     │   │ Virtual-Kubelet (:10250)       │  │
│  │  • kine (SQLite WAL :2379)   │◄──┤  • /exec /attach /portForward  │  │
│  │  • kube-apiserver (:6444)    │   │  • /containerLogs              │  │
│  │  • kube-controller-manager   │   │  • /stats/summary (metrics)    │  │
│  │  • kube-scheduler            │   └───────┬───────────────┬────────┘  │
│  └──────────────────────────────┘           │               │           │
│  ┌──────────────────────────────┐           ▼               ▼           │
│  │ In-Process Services          │   ┌──────────────┐ ┌───────────────┐  │
│  │  • kube-dns (10.43.0.10:53)  │   │ Runtime      │ │ NetBSD Engine │  │
│  │  • zfs-local PVC provisioner │   │  ocijail     │ │  k3fbsd0 +    │  │
│  │  • bootstrap addons          │   │  ZFS ChainID │ │  epair + pf + │  │
│  └──────────────────────────────┘   │  rctl(8)     │ │  k3lo0 VIPs   │  │
│                                     └──────────────┘ └───────────────┘  │
└─────────────────────────────────────────────────────────────────────────┘
```

```mermaid
flowchart LR
    Client["kubectl / Helm / k9s"] <-->|"HTTPS :6444"| API["kube-apiserver + kine (:2379)"]
    API <-->|"TLS :10250"| VK["Virtual-Kubelet Provider"]
    API -->|"Watches"| Sync["Service/DNS & PVC Reconcilers"]
    VK --> RT["ocijail + ZFS ChainID + rctl"]
    VK --> NET["k3fbsd0 Bridge + epair + k3lo0 + pf"]
    Sync --> NET
    Sync --> DNS["In-Process kube-dns (:53)"]
```

---

## Quick Start (FreeBSD 14.3 / 15.x)

### 1. Prepare FreeBSD Prerequisites

Enable resource accounting (`kern.racct.enable="1"`), packet filter (`pf`), and install `ocijail` (plus `k9s` for interactive cluster inspection):

```sh
pkg install -y ocijail k9s
grep -q 'kern.racct.enable' /boot/loader.conf || echo 'kern.racct.enable="1"' >> /boot/loader.conf
sysrc pf_enable=YES
kldload -n zfs pf if_bridge if_epair
service pf onestart
# Reboot if kern.racct.enable was not previously 1
```

### 2. Cross-Compile `k3freebsd` and Upstream Payload

Build `k3freebsd` and the pure-Go upstream payload (`kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `kubectl`, `metrics-server`) for `freebsd/amd64` (or `GOARCH=arm64`):

```sh
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/freebsd-amd64/k3freebsd ./cmd/k3freebsd
./scripts/build-payload-freebsd.sh dist/freebsd-amd64/bin
```

Install the binaries onto your FreeBSD host:

```sh
install -m 0755 k3freebsd /usr/local/bin/k3freebsd
mkdir -p /usr/local/libexec/k3freebsd/bin
install -m 0755 bin/* /usr/local/libexec/k3freebsd/bin/
ln -sf /usr/local/libexec/k3freebsd/bin/kubectl /usr/local/bin/kubectl
```

### 3. Verify Host & Start the Server

```sh
k3freebsd doctor
k3freebsd server
```

In a second terminal, point `KUBECONFIG` at the generated admin kubeconfig and run `kubectl` or `k9s`:

```sh
export KUBECONFIG=/var/db/k3freebsd/k3freebsd.kubeconfig
kubectl get nodes -o wide
k9s
```

---

## CLI Reference

Usage: `k3freebsd <server|status|doctor|hook> [flags]`

### `k3freebsd doctor`

Checks host kernel and tooling readiness (`kern.racct.enable=1`, `ocijail --version`, `pfctl -si` enabled) and prints actionable remediation commands. Exits `0` if all checks pass, `1` otherwise.

### `k3freebsd status`

Reads the running node snapshot from `<run-dir>/server.status.json` and prints node name, PID, API server port, kubeconfig path, and supervised component states.

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--run-dir` | `/var/run/k3freebsd` | Volatile runtime root containing `server.status.json` |

### `k3freebsd server`

Boots the full control plane (`kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`), PKI, Virtual-Kubelet (`:10250`), in-process `kube-dns` (`:53`), `zfs-local` PVC provisioner, and `pf`/`k3fbsd0`/`k3lo0` networking.

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--data-dir` | `/var/db/k3freebsd` | Persistent state root (SQLite DB, PKI, manifests, ZFS/UFS layers, IPAM state) |
| `--run-dir` | `/var/run/k3freebsd` | Volatile runtime root (`server.status.json`, `ocijail` state, pod bundles/logs) |
| `--payload-bin-dir` | `/usr/local/libexec/k3freebsd/bin` | Directory containing `kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `kubectl`, and optional `metrics-server` |
| `--bind-address` | `0.0.0.0` | API server HTTPS bind address |
| `--node-name` | `<hostname>` (fallback `k3freebsd-node`) | Kubernetes `Node` object name |
| `--node-ip` | Auto-detected from default route (fallback `127.0.0.1`) | Node IPv4 address |
| `--ext-interface` | Auto-detected from `route -n get default` | External egress interface for pod SNAT |
| `--apiserver-port` | `6444` | API server HTTPS port |
| `--kine-port` | `2379` | `kine` SQLite WAL listen port (`127.0.0.1`) |
| `--kubelet-port` | `10250` | Virtual-Kubelet HTTPS port |
| `--pod-cidr` | `10.42.0.0/16` | Cluster pod CIDR |
| `--node-pod-cidr` | `10.42.0.0/24` | Node pod CIDR (must reside inside `--pod-cidr`) |
| `--service-cidr` | `10.43.0.0/16` | Service `ClusterIP` CIDR (must not overlap `--pod-cidr`) |
| `--cluster-dns` | `10.43.0.10` | Cluster DNS VIP (must reside inside `--service-cidr`) |
| `--cluster-domain` | `cluster.local` | Cluster DNS domain |
| `--zfs-pool` | `""` (auto-defaults to `k3pool/k3freebsd`) | ZFS dataset root; auto-bootstraps sparse `zpool.img` if absent |
| `--storage-driver` | `auto` | Storage backend: `auto`, `zfs`, or `ufs` |

### `k3freebsd hook net-setup`

OCI `createRuntime` hook entrypoint reading OCI `state.json` from `stdin` to attach a VNET `epair` interface to a jail.

| Flag | Default | Description |
| :--- | :--- | :--- |
| `--pod-uid` | `""` | Optional pod UID override (defaults to `io.kubernetes.pod.uid` annotation or container ID) |

---

## Documentation

Browse the full documentation index in [docs/README.md](docs/README.md):

- [Purpose & Goals](docs/purpose.md)
- [Architecture & Design](docs/architecture.md)
- [User Guide](docs/user-guide.md)
- [Running & Operations](docs/running.md)
- [How-To Recipes & Troubleshooting](docs/how-to.md)
- [Developer Guide](docs/developer-guide.md)
- [AI Agent Guide](docs/ai-agent-guide.md)
- [Diagrams](docs/diagrams/README.md)
