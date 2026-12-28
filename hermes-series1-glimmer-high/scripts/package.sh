#!/bin/sh
# Build and package the Lambda zip. Local only: no AWS calls.
# Usage: ./scripts/package.sh
set -eu
cd "$(dirname "$0")/.."
mkdir -p build
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o build/bootstrap ./cmd/lambda
cd build && zip -j tag-compliance.zip bootstrap
ls -lh build/tag-compliance.zip
