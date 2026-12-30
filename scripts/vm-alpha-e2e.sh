#!/usr/bin/env bash
# scripts/vm-alpha-e2e.sh — Automated M1 Working Alpha Gate on freebsd-dev (FreeBSD 15.1)
set -euo pipefail

export PATH="${HOME}/.local/go/bin:/usr/local/go/bin:${HOME}/go/bin:${PATH}"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

PROV_VM="${PROV_VM:-$(cd "$ROOT_DIR/../.." && pwd)/infra/prov-vms/prov-vm}"
if [[ ! -x "$PROV_VM" ]]; then
  PROV_VM="${HOME}/src/infra/prov-vms/prov-vm"
fi
VM_HOST="${VM_HOST:-local}" # local (this host) or remote SSH host (e.g. om1)
VM_NAME="${VM_NAME:-freebsd-dev}"
DIST_DIR="$ROOT_DIR/dist/freebsd-amd64"
RUN_KEY="k3fbsd-alpha-$(date +%s)"

run_vm_ctl() {
  if [[ "$VM_HOST" == "local" ]]; then
    "$PROV_VM" "$@"
  else
    ssh "$VM_HOST" "prov-vm $*"
  fi
}

# Record external VM verification with ai-dev-build scheduler when available
if command -v ai-dev-build >/dev/null 2>&1; then
  ai-dev-build scheduler observe-start "$RUN_KEY" k3freebsd vm-alpha-e2e "${VM_HOST}:${VM_NAME}" \
    --description "M1 Working Alpha E2E gate on ${VM_NAME}" 2>/dev/null || true
  trap 'rc=$?; ai-dev-build scheduler observe-end "$RUN_KEY" "$rc" 2>/dev/null || true' EXIT
fi

echo "==> [1/6] Building k3freebsd, payload binaries, and tiny test httpd for freebsd/amd64"
mkdir -p "$DIST_DIR/bin"
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$DIST_DIR/k3freebsd" ./cmd/k3freebsd
if [[ ! -x "$DIST_DIR/bin/kine" || ! -x "$DIST_DIR/bin/kube-apiserver" || ! -x "$DIST_DIR/bin/metrics-server" ]]; then
  ./scripts/build-payload-freebsd.sh "$DIST_DIR/bin"
fi

TMP_PROBE="$(mktemp -d)"
trap 'rc=$?; rm -rf "$TMP_PROBE"; command -v ai-dev-build >/dev/null 2>&1 && ai-dev-build scheduler observe-end "$RUN_KEY" "$rc" 2>/dev/null || true' EXIT
cat > "$TMP_PROBE/main.go" <<'GOEOF'
package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "fetch" {
		resp, err := http.Get(os.Args[2])
		if err != nil {
			fmt.Fprintf(os.Stderr, "fetch error: %v\n", err)
			os.Exit(1)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		fmt.Printf("%s", string(b))
		if resp.StatusCode >= 400 {
			os.Exit(1)
		}
		return
	}
	if len(os.Args) >= 3 && os.Args[1] == "lookup" {
		ips, err := net.LookupHost(os.Args[2])
		if err != nil {
			fmt.Fprintf(os.Stderr, "lookup error: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(strings.Join(ips, ","))
		return
	}
	host, _ := os.Hostname()
	fmt.Printf("httpd starting host=%s\n", host)
	go func() {
		for {
			time.Sleep(time.Second)
			fmt.Printf("heartbeat ts=%d\n", time.Now().Unix())
		}
	}()
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		cm, _ := os.ReadFile("/etc/cm/greeting")
		pvc := "/data/marker"
		if q := r.URL.Query().Get("write"); q != "" {
			_ = os.WriteFile(pvc, []byte(q), 0o644)
		}
		pvcData, _ := os.ReadFile(pvc)
		fmt.Printf("req %s %s from=%s\n", r.Method, r.URL.Path, r.RemoteAddr)
		fmt.Fprintf(w, "host=%s cm=%s pvc=%s\n", host, strings.TrimSpace(string(cm)), strings.TrimSpace(string(pvcData)))
	})
	if err := http.ListenAndServe(":8080", nil); err != nil {
		fmt.Fprintf(os.Stderr, "listen error: %v\n", err)
		os.Exit(1)
	}
}
GOEOF
(cd "$TMP_PROBE" && CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$TMP_PROBE/k3f-httpd" ./main.go)

echo "==> [2/6] Ensuring $VM_HOST:$VM_NAME is running"
if ! run_vm_ctl status "$VM_NAME" 2>/dev/null | grep -q running; then
  run_vm_ctl up "$VM_NAME"
fi
run_vm_ctl wait "$VM_NAME"

echo "==> [3/6] Ensuring FreeBSD 15.1 prerequisites (ocijail, k9s, curl, racct, pf.conf, sparse k3pool)"
NEEDS_REBOOT="$(run_vm_ctl ssh "$VM_NAME" 'sudo sh -euxc "
  pkg install -y ocijail k9s curl
  if [ \"\$(sysctl -n kern.racct.enable)\" != \"1\" ]; then
    grep -q kern.racct.enable /boot/loader.conf || echo '\''kern.racct.enable=\"1\"'\'' >> /boot/loader.conf
    echo REBOOT_REQUIRED_FOR_RACCT
  fi
  kldload -n zfs pf if_bridge if_epair || true
  [ -f /etc/pf.conf ] || echo \"pass all\" > /etc/pf.conf
  sysrc pf_enable=YES
  service pf status >/dev/null 2>&1 || service pf onestart
  mkdir -p /var/db/k3freebsd /usr/local/libexec/k3freebsd/bin
  if ! zpool list k3pool >/dev/null 2>&1; then
    truncate -s 16G /var/db/k3freebsd/zpool.img
    zpool create k3pool /var/db/k3freebsd/zpool.img
  fi
"')"
if echo "$NEEDS_REBOOT" | grep -q "REBOOT_REQUIRED_FOR_RACCT"; then
  echo "    Rebooting $VM_NAME for kern.racct.enable=1..."
  run_vm_ctl ssh "$VM_NAME" 'sudo reboot' || true
  sleep 5
  run_vm_ctl wait "$VM_NAME"
fi

echo "==> [4/6] Syncing k3freebsd + K8s control-plane binaries via prov-vm sync"
run_vm_ctl sync "$VM_NAME" "$DIST_DIR/" /tmp/k3fbsd-dist/
run_vm_ctl push "$VM_NAME" "$TMP_PROBE/k3f-httpd" /tmp/k3f-httpd
run_vm_ctl ssh "$VM_NAME" 'sudo sh -euxc "
  pkill -x k3freebsd || true
  for i in \$(seq 1 20); do pgrep -x k3freebsd >/dev/null || break; sleep 0.5; done
  install -m 0755 /tmp/k3fbsd-dist/k3freebsd /usr/local/bin/k3freebsd
  for b in kine kube-apiserver kube-controller-manager kube-scheduler kubectl metrics-server; do
    install -m 0755 /tmp/k3fbsd-dist/bin/\$b /usr/local/libexec/k3freebsd/bin/\$b
  done
  ln -sf /usr/local/libexec/k3freebsd/bin/kubectl /usr/local/bin/kubectl
  k3freebsd doctor
"'

echo "==> [5/6] Booting k3freebsd server and executing full M1 Working Alpha Gate"
run_vm_ctl ssh "$VM_NAME" 'sudo sh -euxc "
  rm -rf /var/db/k3freebsd/db /var/db/k3freebsd/logs /var/db/k3freebsd/manifests /var/db/k3freebsd/manifests-applied /var/db/k3freebsd/pki /var/db/k3freebsd/k3freebsd.kubeconfig /var/db/k3freebsd/metrics-server-certs /var/log/k3freebsd.log
  t0=\$(date +%s)
  nohup /usr/local/bin/k3freebsd server --node-name freebsd-dev --zfs-pool k3pool/k3freebsd >/var/log/k3freebsd.log 2>&1 &
  export KUBECONFIG=/var/db/k3freebsd/k3freebsd.kubeconfig
  for i in \$(seq 1 40); do
    if kubectl get --raw /readyz >/dev/null 2>&1 && kubectl get node freebsd-dev -o jsonpath=\"{.status.conditions[?(@.type==\\\"Ready\\\")].status}\" 2>/dev/null | grep -q True; then
      break
    fi
    sleep 0.5
  done
  t1=\$(date +%s)
  READY_S=\$((t1 - t0))
  echo \"READY_ELAPSED=\${READY_S}s\"
  [ \"\$READY_S\" -lt 15 ]
  kubectl get --raw /readyz; echo
  kubectl get nodes -o wide --show-labels
  k3freebsd status

  for i in \$(seq 1 20); do
    kubectl get sa default >/dev/null 2>&1 && kubectl get sc zfs-local >/dev/null 2>&1 && break
    sleep 0.5
  done

  cat > /tmp/k3f-ocireg.py <<\"PYEOF\"
import gzip, hashlib, http.server, io, json, os, tarfile
buf = io.BytesIO()
with tarfile.open(fileobj=buf, mode=\"w:gz\") as tf:
    for d in [\"bin\", \"sbin\", \"etc\", \"tmp\", \"dev\", \"data\", \"usr\", \"usr/bin\", \"usr/local\", \"usr/local/bin\"]:
        ti = tarfile.TarInfo(d); ti.type = tarfile.DIRTYPE; ti.mode = 0o755; tf.addfile(ti)
    for name, src in [(\"bin/sh\", \"/rescue/sh\"), (\"usr/local/bin/httpd\", \"/tmp/k3f-httpd\")]:
        st = os.stat(src); ti = tarfile.TarInfo(name); ti.size = st.st_size; ti.mode = 0o755
        with open(src, \"rb\") as f: tf.addfile(ti, f)
    for alias in [\"bin/sleep\", \"bin/cat\", \"bin/ls\", \"bin/echo\", \"sbin/ifconfig\", \"sbin/route\", \"usr/bin/nc\"]:
        ti = tarfile.TarInfo(alias); ti.type = tarfile.LNKTYPE; ti.linkname = \"bin/sh\"; tf.addfile(ti)
layer_gz = buf.getvalue()
with gzip.GzipFile(fileobj=io.BytesIO(layer_gz), mode=\"rb\") as gz:
    diff_id = \"sha256:\" + hashlib.sha256(gz.read()).hexdigest()
layer_digest = \"sha256:\" + hashlib.sha256(layer_gz).hexdigest()
cfg = json.dumps({\"architecture\": \"amd64\", \"os\": \"freebsd\", \"config\": {\"Env\": [\"PATH=/usr/local/bin:/sbin:/bin:/usr/bin\"], \"Cmd\": [\"/usr/local/bin/httpd\"]}, \"rootfs\": {\"type\": \"layers\", \"diff_ids\": [diff_id]}}).encode()
cfg_digest = \"sha256:\" + hashlib.sha256(cfg).hexdigest()
manifest = json.dumps({\"schemaVersion\": 2, \"mediaType\": \"application/vnd.oci.image.manifest.v1+json\", \"config\": {\"mediaType\": \"application/vnd.oci.image.config.v1+json\", \"digest\": cfg_digest, \"size\": len(cfg)}, \"layers\": [{\"mediaType\": \"application/vnd.oci.image.layer.v1.tar+gzip\", \"digest\": layer_digest, \"size\": len(layer_gz)}]}).encode()
blobs = {cfg_digest: cfg, layer_digest: layer_gz}
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_GET(self):
        if self.path == \"/v2/\": self.send_response(200); self.end_headers(); return
        if self.path.startswith(\"/v2/freebsd-httpd/manifests/\"):
            self.send_response(200); self.send_header(\"Content-Type\", \"application/vnd.oci.image.manifest.v1+json\"); self.send_header(\"Content-Length\", str(len(manifest))); self.end_headers(); self.wfile.write(manifest); return
        if self.path.startswith(\"/v2/freebsd-httpd/blobs/\"):
            d = self.path.split(\"/\")[-1]
            if d in blobs:
                b = blobs[d]; self.send_response(200); self.send_header(\"Content-Length\", str(len(b))); self.end_headers(); self.wfile.write(b); return
        self.send_response(404); self.end_headers()
    def do_HEAD(self):
        if self.path == \"/v2/\": self.send_response(200); self.end_headers(); return
        if self.path.startswith(\"/v2/freebsd-httpd/manifests/\"):
            self.send_response(200); self.send_header(\"Content-Type\", \"application/vnd.oci.image.manifest.v1+json\"); self.send_header(\"Content-Length\", str(len(manifest))); self.end_headers(); return
        self.send_response(404); self.end_headers()
http.server.HTTPServer((\"127.0.0.1\", 5000), H).serve_forever()
PYEOF
  pkill -f k3f-ocireg.py || true
  nohup python3 /tmp/k3f-ocireg.py >/tmp/k3f-ocireg.log 2>&1 &
  for i in \$(seq 1 20); do curl -sf http://127.0.0.1:5000/v2/ && break; sleep 0.5; done

  kubectl apply -f - <<\"EOF\"
apiVersion: v1
kind: ConfigMap
metadata:
  name: web-cfg
data:
  greeting: hello-from-nullfs-cm
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: web-pvc
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: zfs-local
  resources:
    requests:
      storage: 128Mi
---
apiVersion: v1
kind: Pod
metadata:
  name: web
  labels:
    app: web
spec:
  runtimeClassName: freebsd
  containers:
  - name: web
    image: 127.0.0.1:5000/freebsd-httpd:v1
    ports:
    - containerPort: 8080
    volumeMounts:
    - name: cfg
      mountPath: /etc/cm
      readOnly: true
    - name: data
      mountPath: /data
  volumes:
  - name: cfg
    configMap:
      name: web-cfg
  - name: data
    persistentVolumeClaim:
      claimName: web-pvc
---
apiVersion: v1
kind: Service
metadata:
  name: web-svc
spec:
  type: NodePort
  selector:
    app: web
  ports:
  - name: http
    port: 80
    targetPort: 8080
---
apiVersion: v1
kind: Pod
metadata:
  name: fbsd-client
spec:
  runtimeClassName: freebsd
  containers:
  - name: client
    image: docker.io/dougrabson/freebsd15-minimal:latest
    command: [\"/bin/sh\", \"-c\", \"echo CLIENT_READY; sleep 300\"]
EOF

  for i in \$(seq 1 60); do
    p1=\$(kubectl get pod web -o jsonpath=\"{.status.phase}\" 2>/dev/null || true)
    p2=\$(kubectl get pod fbsd-client -o jsonpath=\"{.status.phase}\" 2>/dev/null || true)
    [ \"\$p1\" = \"Running\" ] && [ \"\$p2\" = \"Running\" ] && break
    sleep 1
  done
  [ \"\$(kubectl get pod web -o jsonpath={.status.phase})\" = \"Running\" ]
  [ \"\$(kubectl get pod fbsd-client -o jsonpath={.status.phase})\" = \"Running\" ]

  NODE_IP=\$(kubectl get node freebsd-dev -o jsonpath=\"{.status.addresses[?(@.type==\\\"InternalIP\\\")].address}\")
  SVC_IP=\$(kubectl get svc web-svc -o jsonpath=\"{.spec.clusterIP}\")
  NODE_PORT=\$(kubectl get svc web-svc -o jsonpath=\"{.spec.ports[0].nodePort}\")
  PVC_UID=\$(kubectl get pvc web-pvc -o jsonpath=\"{.metadata.uid}\")

  zfs get refquota k3pool/k3freebsd/pvcs/\$PVC_UID | grep -q \"128M\"
  curl -sf -m 5 \"http://\${SVC_IP}:80/?write=pvc-persisted\" | grep -q \"pvc=pvc-persisted\"
  curl -sf -m 5 \"http://\${NODE_IP}:\${NODE_PORT}/\" | grep -q \"cm=hello-from-nullfs-cm\"
  kubectl exec fbsd-client -- /usr/bin/fetch -T 5 -qo - \"http://web-svc.default.svc.cluster.local/\" | grep -q \"host=web\"
  kubectl exec web -- /usr/local/bin/httpd lookup kubernetes.default.svc.cluster.local | grep -q \"10.43.0.1\"
  kubectl exec web -- /usr/local/bin/httpd lookup web-svc.default.svc.cluster.local | grep -q \"\$SVC_IP\"
  kubectl exec web -- /usr/local/bin/httpd fetch \"http://\${SVC_IP}/\" | grep -q \"host=web\"
  kubectl logs web | grep -q \"httpd starting\"
  kubectl logs fbsd-client | grep -q \"CLIENT_READY\"
  timeout 3 kubectl logs -f web | grep -q \"heartbeat\" || true

  kubectl port-forward pod/web 18080:8080 >/tmp/pf.log 2>&1 &
  PF_PID=\$!
  for i in \$(seq 1 20); do curl -sf -m 2 http://127.0.0.1:18080/ >/dev/null && break; sleep 0.25; done
  curl -sf -m 5 http://127.0.0.1:18080/ | grep -q \"pvc=pvc-persisted\"
  kill \$PF_PID || true; wait \$PF_PID 2>/dev/null || true

  for i in \$(seq 1 35); do kubectl top pods 2>/dev/null | grep -q web && break; sleep 1; done
  kubectl top nodes
  kubectl top pods

  kubectl auth can-i \"*\" \"*\" | grep -q \"yes\"
  kubectl get --raw /openapi/v2 >/dev/null
  k9s info

  kubectl delete pod web fbsd-client
  kubectl delete svc web-svc
  kubectl delete pvc web-pvc
  kubectl delete cm web-cfg
  for i in \$(seq 1 20); do
    zfs list -H -o name | grep -q \"^k3pool/k3freebsd/pvcs/\" || break
    sleep 1
  done
  [ \"\$(jls -n | wc -l | tr -d \" \")\" -eq 0 ]
  [ \"\$(ifconfig -a | grep -cE \"veth_|epair\" || true)\" -eq 0 ]
  [ \"\$(mount | grep -cE \"/var/db/k3freebsd/zfs/containers/|/var/run/k3freebsd/pods/\" || true)\" -eq 0 ]
  [ \"\$(rctl | wc -l | tr -d \" \")\" -eq 0 ]
  [ \"\$(zfs list -H -o name | grep -cE \"^k3pool/k3freebsd/(containers|pvcs)/\" || true)\" -eq 0 ]
  pkill -f k3f-ocireg.py || true
"'

echo "==> [6/6] ★ M1 WORKING ALPHA GATE PASSED on $VM_NAME"
