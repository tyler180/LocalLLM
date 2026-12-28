#!/usr/bin/env bash
# Build the Lambda zip (arm64, provided.al2023 bootstrap) into build/.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOOS=linux GOARCH=arm64 CGO_ENABLED=0
mkdir -p build
go build -trimpath -ldflags "-s -w" -o build/bootstrap ./cmd/lambda
( cd build && zip -j lambda.zip bootstrap )
echo "built build/lambda.zip"
