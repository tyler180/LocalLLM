#!/usr/bin/env bash
# Build the Go Lambda artifact for deployment.
#
# Produces build/lambda.zip containing a single `bootstrap` binary
# (arm64, CGO disabled, trimmed paths). This is a local build only: it
# does not read AWS credentials and does not contact AWS.
set -euo pipefail

cd "$(dirname "$0")/.."

export GOOS=linux
export GOARCH=arm64
export CGO_ENABLED=0

mkdir -p build
go build -trimpath -ldflags="-s -w" -o build/bootstrap ./cmd/lambda
(cd build && zip -j lambda.zip bootstrap)
echo "Built build/lambda.zip"
