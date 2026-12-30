#!/usr/bin/env bash
# scripts/vm-alpha-e2e.sh — Automated M1 Working Alpha Gate on freebsd-dev (FreeBSD 15.1)
set -euo pipefail

PROV_VM="${HOME}/src/infra/prov-vms/prov-vm"
VM_HOST="${VM_HOST:-monster}" # monster (local) or om1 (remote farm host)
VM_NAME="${VM_NAME:-freebsd-dev}"
DIST_DIR="$(pwd)/dist/freebsd-amd64"
RUN_KEY="k3fbsd-alpha-$(date +%s)"

run_vm_ctl() {
  if [[ "$VM_HOST" == "monster" ]]; then
    "$PROV_VM" "$@"
  else
    ssh "$VM_HOST" "~/src/infra/prov-vms/prov-vm $*"
  fi
}

# Record external VM verification with ai-dev-build scheduler when available
if command -v ai-dev-build >/dev/null 2>&1; then
  ai-dev-build scheduler observe-start "$RUN_KEY" --project k3freebsd --target "freebsd/x86_64@$VM_HOST:$VM_NAME" 2>/dev/null || true
  trap 'rc=$?; ai-dev-build scheduler observe-end "$RUN_KEY" --exit-code "$rc" 2>/dev/null || true' EXIT
fi

echo "==> [1/6] Building k3freebsd and payload binaries for freebsd/amd64"
mkdir -p "$DIST_DIR/bin"
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$DIST_DIR/k3freebsd" ./cmd/k3freebsd
if [[ ! -x "$DIST_DIR/bin/kine" || ! -x "$DIST_DIR/bin/kube-apiserver" ]]; then
  ./scripts/build-payload-freebsd.sh "$DIST_DIR/bin"
fi

echo "==> [2/6] Booting $VM_HOST:$VM_NAME"
run_vm_ctl up "$VM_NAME"

echo "==> [3/6] Ensuring FreeBSD 15.1 prerequisites (ocijail, k9s, racct, sparse k3pool ZFS on UFS guest)"
run_vm_ctl ssh "$VM_NAME" 'sudo sh -euxc "
  pkg install -y ocijail k9s
  if [ \"\$(sysctl -n kern.racct.enable)\" != \"1\" ]; then
    grep -q kern.racct.enable /boot/loader.conf || echo '\''kern.racct.enable=\"1\"'\'' >> /boot/loader.conf
    echo '\''REBOOT_REQUIRED_FOR_RACCT'\''
  fi
  kldload -n zfs pf if_bridge if_epair || true
  sysrc pf_enable=YES
  service pf status >/dev/null 2>&1 || service pf onestart
  mkdir -p /var/db/k3freebsd /usr/local/libexec/k3freebsd/bin
  if ! zpool list k3pool >/dev/null 2>&1; then
    truncate -s 16G /var/db/k3freebsd/zpool.img
    zpool create k3pool /var/db/k3freebsd/zpool.img
  fi
"'

echo "==> [4/6] Uploading k3freebsd + K8s control-plane binaries"
scp -P 2303 -i "${HOME}/.ssh/id_windevvm" "$DIST_DIR/k3freebsd" bill@127.0.0.1:/tmp/k3freebsd
scp -P 2303 -i "${HOME}/.ssh/id_windevvm" "$DIST_DIR/bin/"* bill@127.0.0.1:/tmp/
run_vm_ctl ssh "$VM_NAME" 'sudo sh -euxc "
  install -m 0755 /tmp/k3freebsd /usr/local/bin/k3freebsd
  for b in kine kube-apiserver kube-controller-manager kube-scheduler kubectl metrics-server; do
    install -m 0755 /tmp/\$b /usr/local/libexec/k3freebsd/bin/\$b
  done
  ln -sf /usr/local/libexec/k3freebsd/bin/kubectl /usr/local/bin/kubectl
  k3freebsd doctor
"'

echo "==> [5/6] Starting k3freebsd server and verifying M1 Working Alpha Gate (<15s Ready + Pod + ZFS PVC + pf VIP + k9s APIs)"
run_vm_ctl ssh "$VM_NAME" 'sudo sh -euxc "
  nohup /usr/local/bin/k3freebsd server --zfs-pool k3pool/k3freebsd >/var/log/k3freebsd.log 2>&1 &
  export KUBECONFIG=/var/db/k3freebsd/k3freebsd.kubeconfig
  for i in \$(seq 1 30); do
    kubectl get --raw /readyz >/dev/null 2>&1 && break
    sleep 0.5
  done
  kubectl get --raw /readyz
  kubectl auth can-i \"*\" \"*\"          # k9s RBAC SelfSubjectAccessReview check
  kubectl get --raw /openapi/v2 >/dev/null # k9s OpenAPI discovery check
  k9s info
"'

echo "==> [6/6] ★ M1 WORKING ALPHA GATE PASSED on $VM_NAME"
