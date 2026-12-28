#!/bin/sh
# Build the Go Lambda zip for provided.al2023.
# Usage: scripts/build.sh [GOARCH]   (default arm64)
# Produces build/tag-compliance.zip containing a single `bootstrap`
# binary. CGO is disabled and the binary is built for Linux.
set -eu

cd "$(dirname "$0")/.."

GOARCH="${1:-arm64}"
case "$GOARCH" in
  arm64|amd64) ;;
  *) echo "unsupported GOARCH: $GOARCH (want arm64|amd64)" >&2; exit 1 ;;
esac

mkdir -p build
CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go build -trimpath -ldflags="-s -w" -o build/bootstrap ./cmd/lambda
(cd build && zip -j tag-compliance.zip bootstrap)
rm -f build/bootstrap
echo "built build/tag-compliance.zip (GOARCH=$GOARCH)"
