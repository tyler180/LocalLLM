#!/bin/sh
# Build the Go Lambda binary for Linux/arm64 and zip it as `bootstrap`.
# Usage: sh scripts/build.sh [output.zip]   (default: build/tag-compliance.zip)
set -eu
cd "$(dirname "$0")/.."
OUT="${1:-build/tag-compliance.zip}"
mkdir -p build
( cd lambda && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags='-s -w' \
  -o ../build/bootstrap ./cmd/tagcompliance )
cd build && zip -j "$(basename "$OUT")" bootstrap >/dev/null
echo "built $OUT"
