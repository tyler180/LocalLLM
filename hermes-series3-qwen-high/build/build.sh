#!/usr/bin/env bash
# Build the tag compliance Lambda for AWS Lambda (provided.al2023, arm64)
# and package it as build/tag-compliance-lambda.zip.
#
# Usage: build/build.sh [output-dir]
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT_DIR="${1:-$ROOT/build}"
ZIP_NAME="tag-compliance-lambda.zip"
BIN_NAME="bootstrap"

cd "$ROOT"

echo "==> Building $BIN_NAME for linux/arm64"
mkdir -p "$OUT_DIR"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags="-s -w" \
  -o "$OUT_DIR/$BIN_NAME" \
  ./cmd/tag-compliance-lambda

echo "==> Packaging $ZIP_NAME"
rm -f "$OUT_DIR/$ZIP_NAME"
(cd "$OUT_DIR" && zip -q -9 "$ZIP_NAME" "$BIN_NAME")

echo "==> Done: $OUT_DIR/$ZIP_NAME"
ls -lh "$OUT_DIR/$ZIP_NAME"