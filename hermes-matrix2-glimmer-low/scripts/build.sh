#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
mkdir -p dist
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o dist/bootstrap ./cmd/lambda
cd dist
zip -j bootstrap.zip bootstrap
echo "Built dist/bootstrap.zip"
