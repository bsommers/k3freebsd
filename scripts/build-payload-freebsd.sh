#!/usr/bin/env bash
# scripts/build-payload-freebsd.sh — Cross-compile pure-Go kine & upstream K8s control-plane binaries for freebsd/amd64
set -euo pipefail

export PATH="${HOME}/.local/go/bin:/usr/local/go/bin:${HOME}/go/bin:${PATH}"

OUT_DIR="${1:-$(pwd)/dist/freebsd-amd64/bin}"
TargetArch="${GOARCH:-amd64}"
K8S_VERSION="${K8S_VERSION:-v1.37.4}"
KINE_VERSION="${KINE_VERSION:-v0.18.0}"
METRICS_SERVER_VERSION="${METRICS_SERVER_VERSION:-v0.7.2}"

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"
WORK_TMP="$(mktemp -d)"
trap 'rm -rf "$WORK_TMP"' EXIT

build_go_module_bin() {
  local name="$1"
  local pkg="$2"
  if [[ -x "$OUT_DIR/$name" ]]; then
    echo "    [cached] $OUT_DIR/$name"
    return 0
  fi
  echo "    [build]  $name ($pkg) -> freebsd/$TargetArch"
  (
    cd "$WORK_TMP"
    local modcache gp
    modcache="$(go env GOMODCACHE)"
    gp="$WORK_TMP/gopath"
    env -u GOBIN GOPATH="$gp" GOMODCACHE="$modcache" \
      CGO_ENABLED=0 GOOS=freebsd GOARCH="$TargetArch" \
      go install -trimpath -ldflags="-s -w" "$pkg"
    if [[ -f "$gp/bin/freebsd_${TargetArch}/$name" ]]; then
      mv "$gp/bin/freebsd_${TargetArch}/$name" "$OUT_DIR/$name"
    elif [[ -f "$gp/bin/$name" ]]; then
      mv "$gp/bin/$name" "$OUT_DIR/$name"
    fi
  )
}

build_k8s_tree_bins() {
  local need_build=0
  for b in kube-apiserver kube-controller-manager kube-scheduler kubectl; do
    [[ -x "$OUT_DIR/$b" ]] || need_build=1
  done
  if [[ "$need_build" -eq 0 ]]; then
    echo "    [cached] Kubernetes control-plane binaries in $OUT_DIR"
    return 0
  fi
  local k8s_src="${K8S_SRC_DIR:-$WORK_TMP/kubernetes}"
  if [[ ! -d "$k8s_src" ]]; then
    echo "    [clone]  kubernetes/kubernetes@${K8S_VERSION} (shallow depth=1)"
    git clone --depth 1 --branch "$K8S_VERSION" https://github.com/kubernetes/kubernetes.git "$k8s_src"
  fi
  (
    cd "$k8s_src"
    if [[ -f pkg/securitycontext/util_darwin.go && ! -f pkg/securitycontext/util_freebsd.go ]]; then
      cp pkg/securitycontext/util_darwin.go pkg/securitycontext/util_freebsd.go
    fi
    for b in kube-apiserver kube-controller-manager kube-scheduler kubectl; do
      [[ -x "$OUT_DIR/$b" ]] && continue
      echo "    [build]  $b -> freebsd/$TargetArch"
      CGO_ENABLED=0 GOOS=freebsd GOARCH="$TargetArch" \
        go build -trimpath -ldflags="-s -w" -o "$OUT_DIR/$b" "./cmd/$b"
    done
  )
}

build_go_module_bin "kine" "github.com/k3s-io/kine@${KINE_VERSION}"
build_k8s_tree_bins
build_go_module_bin "metrics-server" "sigs.k8s.io/metrics-server/cmd/metrics-server@${METRICS_SERVER_VERSION}"

ls -lh "$OUT_DIR"
