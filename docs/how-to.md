# How-To Recipes & Troubleshooting

Step-by-step operational recipes for `k3freebsd` on FreeBSD 14.3 / 15.x, followed by a diagnostic troubleshooting matrix.

---

## Recipe 1: Deploy a Native FreeBSD Pod

Create a Pod running a native FreeBSD OCI image with CPU, memory, and ephemeral-storage limits:

```sh
export KUBECONFIG=/var/db/k3freebsd/k3freebsd.kubeconfig

cat <<'EOF' | kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: fbsd-shell
spec:
  runtimeClassName: freebsd
  containers:
  - name: app
    image: ghcr.io/dfr/freebsd-runtime:15.1
    command: ["/bin/sh", "-c", "while true; do date; sleep 10; done"]
    resources:
      limits:
        cpu: "500m"
        memory: "256Mi"
        ephemeral-storage: "1Gi"
EOF

kubectl wait --for=condition=Ready pod/fbsd-shell --timeout=60s
kubectl logs fbsd-shell --tail=5
kubectl exec -it fbsd-shell -- uname -a
```

---

## Recipe 2: Mount ConfigMaps & Dynamic `zfs-local` PVCs

Deploy a `PersistentVolumeClaim` backed by `zfs-local` alongside a `ConfigMap` mounted read-only via `nullfs`:

```sh
cat <<'EOF' | kubectl apply -f -
apiVersion: v1
kind: ConfigMap
metadata:
  name: app-cfg
data:
  greeting.txt: "hello from nullfs configmap\n"
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: data-pvc
spec:
  accessModes: ["ReadWriteOnce"]
  storageClassName: zfs-local
  resources:
    requests:
      storage: 1Gi
---
apiVersion: v1
kind: Pod
metadata:
  name: stateful-fbsd
spec:
  containers:
  - name: worker
    image: ghcr.io/dfr/freebsd-runtime:15.1
    command: ["/bin/sh", "-c", "cat /etc/cfg/greeting.txt > /data/stamp.txt && sleep 3600"]
    volumeMounts:
    - name: cfg
      mountPath: /etc/cfg
      readOnly: true
    - name: data
      mountPath: /data
  volumes:
  - name: cfg
    configMap:
      name: app-cfg
  - name: data
    persistentVolumeClaim:
      claimName: data-pvc
EOF

kubectl get pvc data-pvc
kubectl exec stateful-fbsd -- cat /data/stamp.txt
```

Verify the underlying ZFS dataset and `refquota`:

```sh
zfs list | grep pvcs
```

---

## Recipe 3: Expose Services via `ClusterIP` & `NodePort`

Expose a Pod over both a `ClusterIP` (`k3lo0` VIP + `pf` `rdr`) and a `NodePort`:

```sh
cat <<'EOF' | kubectl apply -f -
apiVersion: v1
kind: Pod
metadata:
  name: web-fbsd
  labels:
    app: web-fbsd
spec:
  containers:
  - name: http
    image: ghcr.io/dfr/freebsd-runtime:15.1
    command: ["/bin/sh", "-c", "while true; do printf 'HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\nok\n' | nc -l 8080; done"]
    ports:
    - containerPort: 8080
---
apiVersion: v1
kind: Service
metadata:
  name: web-fbsd
spec:
  type: NodePort
  selector:
    app: web-fbsd
  ports:
  - name: http
    port: 80
    targetPort: 8080
    nodePort: 30080
EOF
```

Verify host-to-ClusterIP (`k3lo0`), NodePort, and DNS resolution:

```sh
CLUSTER_IP=$(kubectl get svc web-fbsd -o jsonpath='{.spec.clusterIP}')
fetch -qo - "http://${CLUSTER_IP}:80"
fetch -qo - "http://127.0.0.1:30080"

# From inside another Pod (kube-dns on 10.43.0.10):
kubectl exec fbsd-shell -- drill web-fbsd.default.svc.cluster.local @10.43.0.10
```

---

## Recipe 4: Monitor & Debug with `k9s` & `kubectl top`

1. Verify Virtual-Kubelet `/stats/summary` and `metrics-server` availability:
   ```sh
   kubectl get --raw /api/v1/nodes/$(hostname)/proxy/stats/summary | head -c 400
   kubectl top nodes
   kubectl top pods -A
   ```
2. Launch `k9s`:
   ```sh
   export KUBECONFIG=/var/db/k3freebsd/k3freebsd.kubeconfig
   k9s
   ```
   - Press `l` on any Pod to tail logs.
   - Press `s` to open an interactive shell with terminal resize (`TIOCSWINSZ`).
   - Press `Shift-F` to forward a container port to `localhost`.
   - Type `:pulses` to inspect cluster CPU, memory, and workload health.

---

## Recipe 5: Run on a UFS Root Disk (Sparse ZFS Pool or `--storage-driver=ufs`)

If your FreeBSD host boots from UFS (no native `zroot`), choose one of two options:

### Option A: Automatic Sparse File-Backed ZFS Pool (Recommended)
With `--storage-driver=auto` (default) and `zfs.ko` loaded, `k3freebsd` automatically creates a 16 GiB sparse file at `/var/db/k3freebsd/zpool.img` and creates `k3pool`. To pre-size a custom sparse pool:

```sh
kldload -n zfs
mkdir -p /var/db/k3freebsd
truncate -s 32G /var/db/k3freebsd/zpool.img
zpool create k3pool /var/db/k3freebsd/zpool.img
k3freebsd server --zfs-pool k3pool/k3freebsd
```

### Option B: Pure UFS Directory Mode
When ZFS kernel support is unavailable or undesired:

```sh
k3freebsd server --storage-driver=ufs
```

Layers, containers, and PVCs are stored under `/var/db/k3freebsd/ufs/`.

---

## Recipe 6: Inspect Live FreeBSD Kernel State

Observe every Kubernetes abstraction directly in FreeBSD userland/kernel tables:

```sh
# Running jails & VNET instances
jls -v

# Bridge, epair (veth_<8chars>), and k3lo0 VIP aliases
ifconfig k3fbsd0
ifconfig -g epair
ifconfig k3lo0

# Active pf rules in k3freebsd anchors
pfctl -a "k3freebsd/base" -sn -sr
pfctl -a "k3freebsd/services" -sn -sr

# rctl limits and live per-jail accounting
rctl
rctl -u jail:<container-id>:

# ZFS layer snapshots, container clones, and PVCs
zfs list -t all -r k3pool/k3freebsd
```

---

## Recipe 7: Clean Teardown & Reset

1. **Delete workloads first** (triggers the 6-step panic-safe VNET teardown and releases ZFS clones/PVCs):
   ```sh
   kubectl delete pod --all -A
   kubectl delete pvc --all -A
   ```
2. **Stop `k3freebsd server` gracefully** (`SIGINT` or `SIGTERM`):
   ```sh
   pkill -TERM -x k3freebsd
   ```
3. **Verify zero leaked kernel state:**
   ```sh
   jls
   ifconfig -g epair
   rctl
   ```
4. **Full state wipe (optional, destructive):**
   ```sh
   zpool destroy k3pool 2>/dev/null || true
   ifconfig k3fbsd0 destroy 2>/dev/null || true
   ifconfig k3lo0 destroy 2>/dev/null || true
   pfctl -a "k3freebsd/base" -F all 2>/dev/null || true
   pfctl -a "k3freebsd/services" -F all 2>/dev/null || true
   rm -rf /var/db/k3freebsd /var/run/k3freebsd
   ```

---

## Troubleshooting Matrix

| Symptom | Likely Cause | Diagnostic Command | Fix |
| :--- | :--- | :--- | :--- |
| `k3freebsd doctor` fails `kern.racct.enable` | `racct` not enabled at boot | `sysctl -n kern.racct.enable` | Add `kern.racct.enable="1"` to `/boot/loader.conf` and reboot |
| `k3freebsd doctor` fails `ocijail` | `ocijail` package missing | `which ocijail && ocijail --version` | `pkg install -y ocijail` |
| `k3freebsd doctor` fails `pf` | `pf` disabled or module unloaded | `pfctl -si` | `kldload -n pf && sysrc pf_enable=YES && service pf onestart` |
| `workdir ... is already locked` | Second `k3freebsd server` running | `k3freebsd status` | Stop existing instance (`pkill -TERM -x k3freebsd`) before restarting |
| `missing binary ... (populate --payload-bin-dir)` | Payload binaries missing or wrong path | `ls -l /usr/local/libexec/k3freebsd/bin` | Run `./scripts/build-payload-freebsd.sh` and copy binaries or pass `--payload-bin-dir` |
| Host cannot reach `ClusterIP` (`10.43.x.x`) | Missing `k3lo0` VIP or `net.pf.filter_local=1` | `ifconfig k3lo0; sysctl net.pf.filter_local; pfctl -a k3freebsd/services -sn` | Verify `service pf status`, `k3lo0` alias exists, and `/etc/pf.conf` has `# BEGIN k3freebsd-*` anchors |
| Pod fails with `[PLATFORM_MISMATCH]` | OCI image lacks `freebsd/<arch>` manifest | `kubectl describe pod <name>` | Use a FreeBSD-native OCI image matching host architecture (`amd64` or `arm64`) |
| `zpool ... unavailable` with `--storage-driver=zfs` | Named pool does not exist and no sparse fallback | `zpool list` | Create the pool, omit `--zfs-pool` for sparse `k3pool`, or use `--storage-driver=ufs` |
| `kubectl top` returns `Metrics API not available` | `metrics-server` binary missing or still starting | `ls -l /usr/local/libexec/k3freebsd/bin/metrics-server; kubectl get apiservice v1beta1.metrics.k8s.io` | Ensure `metrics-server` binary is in `--payload-bin-dir` and wait ~15s for scrape |
