#!/bin/sh
# Build the Lambda deployment zip for provided.al2023 (arm64).
# Local only: no AWS calls. Output: build/tag-compliance.zip
set -eu
cd "$(dirname "$0")/.."
mkdir -p build
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o build/bootstrap ./cmd/lambda
rm -f build/tag-compliance.zip
(cd build && zip -q tag-compliance.zip bootstrap)
echo "built build/tag-compliance.zip"
