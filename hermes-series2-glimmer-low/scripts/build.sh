#!/usr/bin/env bash
# Build the Lambda zip locally. No AWS calls. Requires Go; produces
# build/function.zip containing the `bootstrap` binary for go1.x.
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p build
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o build/bootstrap .
( cd build && zip -j function.zip bootstrap )
echo "built build/function.zip"
