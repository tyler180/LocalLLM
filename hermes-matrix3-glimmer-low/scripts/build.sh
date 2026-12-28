#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
mkdir -p build
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/bootstrap ./cmd/lambda
cd build
zip -j tag-lambda.zip bootstrap
echo "built build/tag-lambda.zip"
