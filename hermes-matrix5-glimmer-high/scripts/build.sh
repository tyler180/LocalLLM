#!/usr/bin/env bash
# Build the Lambda zip for the provided.al2023 Go runtime.
# Produces build/tag-compliance.zip containing a single `bootstrap`
# binary built for linux/amd64. No AWS calls are made.
set -euo pipefail

cd "$(dirname "$0")/.."

export GOOS=linux
export GOARCH=amd64
export CGO_ENABLED=0

mkdir -p build
go build -trimpath -ldflags="-s -w" -o build/bootstrap ./cmd/lambda
( cd build && zip -j tag-compliance.zip bootstrap )
echo "built build/tag-compliance.zip"
ls -lh build/tag-compliance.zip
