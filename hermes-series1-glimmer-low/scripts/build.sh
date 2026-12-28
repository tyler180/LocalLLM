#!/bin/sh
# Build the Lambda zip locally (no AWS calls). Produces build/bootstrap.zip.
set -eu
cd "$(dirname "$0")/.."
mkdir -p build
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/bootstrap ./cmd/lambda
cd build && zip -j bootstrap.zip bootstrap
echo "Built build/bootstrap.zip"
