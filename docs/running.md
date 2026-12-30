# Running & Operations Reference

This guide covers host preparation, building binaries, configuring `k3freebsd server`, inspecting runtime health, and shutting down cleanly on FreeBSD 14.3 / 15.x.

---

## FreeBSD Host Prerequisites

### Kernel & Boot Configuration

1. **Resource Accounting (`rctl`):**
   `kern.racct.enable` is a boot-time tunable required for container CPU/memory/process limits and `kubectl top` stats.
   ```sh
   grep -q 'kern.racct.enable' /boot/loader.conf || echo 'kern.racct.enable="1"' >> /boot/loader.conf
   ```
   Reboot if `sysctl -n kern.racct.enable` does not return `1`.

2. **Kernel Modules:**
   Load ZFS, `pf`, bridge, and `epair` modules (`k3freebsd` also runs `kldload -n` for `if_bridge`, `if_epair`, and `pf` during network preflight):
   ```sh
   kldload -n zfs pf if_bridge if_epair
   ```

3. **Packet Filter (`pf`):**
   Enable and start `pf` so `pfctl` can load `k3freebsd/*` anchors:
   ```sh
   sysrc pf_enable=YES
   service pf onestart
   ```
   `k3freebsd` never overwrites existing rules in `/etc/pf.conf`. On startup, it idempotently inserts marked blocks (`# BEGIN k3freebsd-translation` and `# BEGIN k3freebsd-filter`) containing `nat-anchor "k3freebsd/*"`, `rdr-anchor "k3freebsd/*"`, and `anchor "k3freebsd/*"` if missing, then validates all generated rules with `pfctl -nf -` before loading.

4. **Packages (`ocijail` & `k9s`):**
   ```sh
   pkg install -y ocijail k9s
   ```

5. **Storage Pool (ZFS or UFS):**
   - **Existing ZFS pool:** Pass `--zfs-pool <pool>/k3freebsd` (e.g., `--zfs-pool zroot/k3freebsd`), or let `k3freebsd` use/create `k3pool/k3freebsd`.
   - **UFS root disk (auto sparse ZFS pool):** If `--storage-driver=auto` (default) and the target pool (`k3pool`) does not exist, `k3freebsd` automatically creates a 16 GiB sparse file at `<data-dir>/zpool.img` and initializes `zpool create k3pool <data-dir>/zpool.img`.
   - **Pure UFS directory mode:** Pass `--storage-driver=ufs` to skip ZFS entirely and store layers, rootfs directories, and PVCs under `<data-dir>/ufs/`.

---

## Building `k3freebsd` and the Payload

Both `k3freebsd` and its supervised Kubernetes control-plane payload are compiled with `CGO_ENABLED=0`.

### Build `k3freebsd`

```sh
# For FreeBSD amd64:
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o dist/freebsd-amd64/k3freebsd ./cmd/k3freebsd

# For FreeBSD arm64:
CGO_ENABLED=0 GOOS=freebsd GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o dist/freebsd-arm64/k3freebsd ./cmd/k3freebsd
```

### Build Upstream Payload (`scripts/build-payload-freebsd.sh`)

`scripts/build-payload-freebsd.sh` cross-compiles `kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `kubectl`, and `metrics-server`:

```sh
# Default: K8S_VERSION=v1.37.4 KINE_VERSION=v0.13.9 METRICS_SERVER_VERSION=v0.7.2 GOARCH=amd64
./scripts/build-payload-freebsd.sh dist/freebsd-amd64/bin
```

Install on the FreeBSD host:

```sh
install -m 0755 dist/freebsd-amd64/k3freebsd /usr/local/bin/k3freebsd
mkdir -p /usr/local/libexec/k3freebsd/bin
install -m 0755 dist/freebsd-amd64/bin/* /usr/local/libexec/k3freebsd/bin/
ln -sf /usr/local/libexec/k3freebsd/bin/kubectl /usr/local/bin/kubectl
```

---

## `k3freebsd server` Flags & Defaults

| Flag | Default | Validation / Notes |
| :--- | :--- | :--- |
| `--data-dir` | `/var/db/k3freebsd` | Required; protected by exclusive `flock` (`k3freebsd.lock`) |
| `--run-dir` | `/var/run/k3freebsd` | Required; holds volatile runtime state |
| `--payload-bin-dir` | `/usr/local/libexec/k3freebsd/bin` | Must contain `kine`, `kube-apiserver`, `kube-controller-manager`, `kube-scheduler`, `kubectl` |
| `--bind-address` | `0.0.0.0` | Valid IP address for `kube-apiserver` |
| `--node-name` | Hostname (`k3freebsd-node` fallback) | Required Kubernetes `Node` name |
| `--node-ip` | Auto-detected from default route (`127.0.0.1` fallback) | Valid IPv4 node address |
| `--ext-interface` | Auto-detected from `route -n get default` | External egress interface for pod SNAT |
| `--apiserver-port` | `6444` | `1..65535`, distinct from `kine` and `kubelet` ports |
| `--kine-port` | `2379` | `1..65535`, distinct from `apiserver` and `kubelet` ports |
| `--kubelet-port` | `10250` | `1..65535`, distinct from `apiserver` and `kine` ports |
| `--pod-cidr` | `10.42.0.0/16` | Cluster pod CIDR; must not overlap `--service-cidr` |
| `--node-pod-cidr` | `10.42.0.0/24` | Node pod CIDR; must reside inside `--pod-cidr` |
| `--service-cidr` | `10.43.0.0/16` | Service VIP CIDR; must not overlap `--pod-cidr` |
| `--cluster-dns` | `10.43.0.10` | Must reside inside `--service-cidr` |
| `--cluster-domain` | `cluster.local` | Valid DNS domain suffix |
| `--zfs-pool` | `""` (`k3pool/k3freebsd` when empty) | Target ZFS dataset root |
| `--storage-driver` | `auto` | `auto`, `zfs`, or `ufs` |

---

## Filesystem Layout

| Path | Persistence | Purpose |
| :--- | :--- | :--- |
| `/var/db/k3freebsd/k3freebsd.lock` | Persistent | Exclusive advisory `flock` preventing dual server instances |
| `/var/db/k3freebsd/k3freebsd.kubeconfig` | Persistent | Admin kubeconfig for `kubectl`, Helm, and `k9s` |
| `/var/db/k3freebsd/db/state.db` | Persistent | `kine` SQLite WAL database (`_journal=WAL&_busy_timeout=30000`) |
| `/var/db/k3freebsd/pki/` | Persistent | Cluster CA, front-proxy CA, apiserver, kubelet, SA keys, component kubeconfigs, and `token.csv` |
| `/var/db/k3freebsd/logs/` | Persistent | Per-component logs (`kine.log`, `kube-apiserver.log`, `kube-controller-manager.log`, `kube-scheduler.log`) |
| `/var/db/k3freebsd/manifests/` | Persistent | Rendered `00-bootstrap.yaml` and SHA-256 digest |
| `/var/db/k3freebsd/manifests-applied/` | Persistent | Applied bootstrap manifests reconciled against `kube-apiserver` |
| `/var/db/k3freebsd/net/ipam.json` | Persistent | Crash-safe Pod IPv4 allocation table |
| `/var/db/k3freebsd/zfs/` (or `ufs/`) | Persistent | Mount base for `layers/`, `containers/`, and `pvcs/` |
| `/var/db/k3freebsd/zpool.img` | Persistent | 16 GiB sparse file-backed `zpool` image (auto-created on UFS hosts when `k3pool` is absent) |
| `/var/run/k3freebsd/server.status.json` | Volatile | Live PID, node name, API port, kubeconfig path, and component states |
| `/var/run/k3freebsd/ocijail/` | Volatile | `ocijail --root` state directory |
| `/var/run/k3freebsd/pods/<pod-uid>/` | Volatile | Per-pod OCI bundles, projected volumes (`ConfigMap`/`Secret`), and container logs |
| `/tmp/k3f-*.sock` | Volatile | Short (`<= 25`-byte) console PTY sockets honoring FreeBSD's 104-byte `SUNPATHLEN` limit |
| `/usr/local/libexec/k3freebsd/bin/` | Static | Cross-compiled `kine`, Kubernetes control-plane binaries, `kubectl`, and optional `metrics-server` |

---

## Health Checks & Diagnostics

### Host Readiness (`k3freebsd doctor`)

```sh
k3freebsd doctor
```

Expected output when healthy:

```text
[PASS] kern.racct.enable      1
[PASS] ocijail                ocijail version ...
[PASS] pf                     pf packet filter enabled
```

### Runtime Status (`k3freebsd status`)

```sh
k3freebsd status
```

Reports the supervisor PID, node name, API server port, kubeconfig path, and `running`/`pid` status for `kine`, `kube-apiserver`, `kube-controller-manager`, and `kube-scheduler`.

### Kubernetes & Kubelet Endpoints

```sh
export KUBECONFIG=/var/db/k3freebsd/k3freebsd.kubeconfig

# Control-plane readiness
kubectl get --raw /readyz

# RBAC & OpenAPI discovery (used by k9s)
kubectl auth can-i "*" "*"
kubectl get --raw /openapi/v2 >/dev/null

# Node & Pod resource stats (Kubelet stats/v1alpha1)
kubectl get --raw /api/v1/nodes/$(hostname)/proxy/stats/summary
```

---

## Graceful Shutdown

Sending `SIGINT` or `SIGTERM` to `k3freebsd server` initiates an orderly shutdown:

1. Context cancellation stops the Virtual-Kubelet HTTP/TLS listener (`:10250`), `kube-dns` listener (`:53`), PVC provisioner loop, and service/DNS reconciler.
2. The process supervisor stops control-plane process groups (`Setpgid: true`) in **reverse dependency order**: `kube-scheduler` → `kube-controller-manager` → `kube-apiserver` → `kine` (sending `SIGTERM`, escalating to `SIGKILL` after the 5s stop timeout).
3. `/var/run/k3freebsd/server.status.json` is removed and the `k3freebsd.lock` advisory `flock` is released.
