#!/bin/sh
# Build the Lambda zip for provided.al2023 (arm64, handler "bootstrap").
# Usage: ./scripts/build.sh
# Output: dist/tag-compliance.zip (contains only the bootstrap binary)
set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
cd "$ROOT"

OUT_DIR="$ROOT/dist"
mkdir -p "$OUT_DIR"
BUILD_DIR="$OUT_DIR/build"
mkdir -p "$BUILD_DIR"

# No network access to AWS; only the Go module proxy is needed for deps.
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -o "$BUILD_DIR/bootstrap" ./cmd/lambda

cd "$BUILD_DIR"
zip -j "$OUT_DIR/tag-compliance.zip" bootstrap

echo "Built $OUT_DIR/tag-compliance.zip"
unzip -l "$OUT_DIR/tag-compliance.zip"
