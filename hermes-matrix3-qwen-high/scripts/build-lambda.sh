#!/usr/bin/env bash
# Builds the tag-compliance Lambda deployment package for AWS Lambda
# (provided.al2023, arm64 by default).
#
# Usage:
#   scripts/build-lambda.sh [output-zip]
#
# Produces a zip whose root contains the `bootstrap` executable, which is
# what the provided.al2023 runtime expects.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUT="${1:-$ROOT/dist/tag-compliance-lambda.zip}"
ARCH="${LAMBDA_ARCH:-arm64}"

cd "$ROOT"

echo "==> gofmt check"
unformatted="$(gofmt -l .)"
if [ -n "$unformatted" ]; then
  echo "gofmt violations:" >&2
  echo "$unformatted" >&2
  exit 1
fi

echo "==> go vet"
go vet ./...

echo "==> building bootstrap (linux/$ARCH)"
mkdir -p "$ROOT/dist/build"
CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" \
  go build -trimpath -ldflags="-s -w" \
  -o "$ROOT/dist/build/bootstrap" \
  ./cmd/tag-compliance-lambda

echo "==> packaging $OUT"
rm -f "$OUT"
( cd "$ROOT/dist/build" && zip -q -X "$OUT" bootstrap )
chmod +x "$OUT" 2>/dev/null || true

echo "==> done: $OUT ($(du -h "$OUT" | cut -f1))"
