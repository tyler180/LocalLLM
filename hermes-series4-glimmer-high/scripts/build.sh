#!/bin/sh
# Build the Go Lambda artifact for the provided.al2023 runtime:
# a zip containing a single `bootstrap` binary (linux/amd64).
# No AWS calls are made. Output: dist/tag-compliance.zip
set -eu

cd "$(dirname "$0")/.."
mkdir -p dist

GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
  -o dist/bootstrap ./cmd/lambda

# Zip from inside dist/ so the archive contains just `bootstrap` at the root.
( cd dist && zip -j tag-compliance.zip bootstrap )
rm -f dist/bootstrap

echo "Built dist/tag-compliance.zip"
unzip -l dist/tag-compliance.zip
