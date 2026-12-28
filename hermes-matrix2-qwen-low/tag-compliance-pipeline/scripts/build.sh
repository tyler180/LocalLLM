#!/usr/bin/env bash
# Build the Lambda binary and package it for deployment.
# Runs entirely offline once Go modules are cached.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

ARCH="${ARCH:-arm64}"
OUT="$ROOT/build"

echo "==> building tag-compliance-lambda (linux/$ARCH)"
mkdir -p "$OUT"
CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" \
  go build -trimpath -ldflags="-s -w" -o "$OUT/tag-compliance-lambda" ./cmd/tag-compliance-lambda

echo "==> packaging $OUT/tag-compliance-lambda.zip"
rm -f "$OUT/tag-compliance-lambda.zip"
( cd "$OUT" && zip -q tag-compliance-lambda.zip tag-compliance-lambda )

echo "==> done: $OUT/tag-compliance-lambda.zip"