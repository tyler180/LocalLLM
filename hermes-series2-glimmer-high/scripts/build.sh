#!/bin/sh
# Build the Lambda deployment zip locally. No AWS calls are made.
# Usage: ./scripts/build.sh [output-dir]
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
OUT=${1:-"$ROOT/build"}
mkdir -p "$OUT"

echo "Building Lambda (linux/arm64, provided.al2023 bootstrap)..."
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 \
  go build -trimpath -ldflags="-s -w" -o "$OUT/bootstrap" "$ROOT/cmd/lambda"

# Zip layout for the custom runtime: the binary must be named
# "bootstrap" at the archive root.
( cd "$OUT" && zip -j "$OUT/lambda.zip" bootstrap >/dev/null )
echo "Wrote $OUT/lambda.zip"
ls -lh "$OUT/lambda.zip"
