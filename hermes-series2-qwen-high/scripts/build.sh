#!/usr/bin/env bash
# Build the tag-compliance Lambda deployment package.
#
# Produces dist/tag-compliance-lambda.zip containing the `bootstrap` binary
# for the Lambda provided.al2023 runtime. Cross-compiles for Linux/arm64 by
# default; override with ARCH=x86_64.
#
# Usage:
#   ./scripts/build.sh          # build + zip
#   ./scripts/build.sh clean    # remove dist/

set -euo pipefail

cd "$(dirname "$0")/.."

DIST_DIR="dist"
ZIP_NAME="tag-compliance-lambda.zip"
ARCH="${ARCH:-arm64}"

if [ "${1:-}" = "clean" ]; then
  rm -rf "$DIST_DIR"
  echo "removed $DIST_DIR/"
  exit 0
fi

mkdir -p "$DIST_DIR"

echo "building bootstrap (linux/${ARCH})..."
GOOS=linux GOARCH="$ARCH" CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$DIST_DIR/bootstrap" ./cmd/lambda

echo "packaging $DIST_DIR/$ZIP_NAME..."
rm -f "$DIST_DIR/$ZIP_NAME"
(cd "$DIST_DIR" && zip -q "$ZIP_NAME" bootstrap)

SHA=$(shasum -a 256 "$DIST_DIR/$ZIP_NAME" | awk '{print $1}')
SIZE=$(du -h "$DIST_DIR/$ZIP_NAME" | awk '{print $1}')
echo "done: $DIST_DIR/$ZIP_NAME ($SIZE, sha256 $SHA)"