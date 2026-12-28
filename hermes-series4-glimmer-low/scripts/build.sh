#!/bin/sh
# Build a Go Lambda zip (bootstrap) for the tag-compliance Lambda.
# Usage: sh scripts/build.sh [output-path]   (default: build/tag-compliance.zip)
set -eu
cd "$(dirname "$0")/.."
OUT="${1:-build/tag-compliance.zip}"
mkdir -p "$(dirname "$OUT")"
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/bootstrap ./cmd/lambda
(cd build && zip -j "$OLDPWD/$OUT" bootstrap)
echo "built $OUT"
