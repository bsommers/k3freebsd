#!/usr/bin/env bash
# scripts/verify.sh — Layered local verification gate for k3freebsd
set -euo pipefail

export PATH="${HOME}/.local/go/bin:/usr/local/go/bin:${HOME}/go/bin:${PATH}"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

TIER="${1:-quick}" # quick | unit | cross | full

echo "==> [1/3] Vet & Format Check"
UNFMT="$(gofmt -l cmd pkg)"
if [[ -n "$UNFMT" ]]; then
  echo "ERROR: unformatted Go files:"
  echo "$UNFMT"
  exit 1
fi
go vet ./...

echo "==> [2/3] Cross-OS Compile Gate (freebsd/amd64, freebsd/arm64, linux/amd64)"
CGO_ENABLED=0 GOOS=freebsd GOARCH=amd64 go build ./...
CGO_ENABLED=0 GOOS=freebsd GOARCH=arm64 go build ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./...

echo "==> [3/3] Host Unit & Contract Suite (-race)"
if [[ "$TIER" == "quick" || "$TIER" == "unit" ]]; then
  go test -race -count=1 ./pkg/...
elif [[ "$TIER" == "full" ]]; then
  go test -race -count=1 -coverprofile=coverage.out ./...
  go tool cover -func=coverage.out | tail -n 1
fi

echo "PASS: verify.sh ($TIER)"
