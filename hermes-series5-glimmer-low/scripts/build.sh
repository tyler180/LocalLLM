#!/bin/sh
# Build the Lambda deployment zip locally (no AWS calls).
# Usage: scripts/build.sh [output-dir]
set -eu
cd "$(dirname "$0")/.."
OUT="${1:-build}"
mkdir -p "$OUT"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "$OUT/bootstrap" ./cmd/lambda
( cd "$OUT" && zip -q bootstrap.zip bootstrap )
echo "Built $OUT/bootstrap.zip"
