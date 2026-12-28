#!/bin/sh
# Build the Lambda zip locally. No AWS calls.
set -eu
cd "$(dirname "$0")/.."
mkdir -p build
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o build/bootstrap ./cmd/lambda
(cd build && zip -j tag-pipeline.zip bootstrap)
echo "built build/tag-pipeline.zip"
