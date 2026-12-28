#!/usr/bin/env bash
# Build the Lambda zip for provided.al2023 (bootstrap binary).
# Usage: scripts/build.sh [amd64|arm64]
# Output: dist/tag-compliance.zip
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
ARCH="${1:-arm64}"
OUT_DIR="$ROOT/dist"
BIN="$OUT_DIR/bootstrap"

mkdir -p "$OUT_DIR"
rm -f "$OUT_DIR/tag-compliance.zip" "$BIN"

CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -ldflags="-s -w" -o "$BIN" "$ROOT/cmd/lambda"

# The zip must contain the binary at its root, named "bootstrap".
( cd "$OUT_DIR" && zip -q -j tag-compliance.zip bootstrap )
rm -f "$BIN"
echo "Built $OUT_DIR/tag-compliance.zip (GOARCH=$ARCH, $(du -h "$OUT_DIR/tag-compliance.zip" | cut -f1))"
