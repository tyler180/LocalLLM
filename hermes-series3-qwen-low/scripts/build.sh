#!/usr/bin/env bash
# Build the Lambda deployment package for provided.al2023 on arm64.
# Produces build/tag-compliance-lambda.zip containing the `bootstrap` binary.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT_DIR="${ROOT}/build"
STAGE_DIR="$(mktemp -d)"
ZIP_PATH="${OUT_DIR}/tag-compliance-lambda.zip"

mkdir -p "${OUT_DIR}"

echo "==> Building Linux/arm64 binary"
cd "${ROOT}"
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" \
  -o "${STAGE_DIR}/bootstrap" ./cmd/lambda

echo "==> Packaging ${ZIP_PATH}"
( cd "${STAGE_DIR}" && zip -q "${ZIP_PATH}" bootstrap )
rm -rf "${STAGE_DIR}"

echo "==> Done: ${ZIP_PATH} ($(du -h "${ZIP_PATH}" | cut -f1))"
