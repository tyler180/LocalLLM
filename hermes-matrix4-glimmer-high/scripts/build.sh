#!/bin/sh
# Build the Lambda package locally. Produces ./lambda.zip in the project
# root, containing a `bootstrap` binary for provided.al2023 (arm64).
# No AWS access is used; this only compiles Go.
set -eu
cd "$(dirname "$0")/.."
export GOOS=linux GOARCH=arm64 CGO_ENABLED=0
go build -trimpath -ldflags="-s -w" -o bootstrap ./cmd/lambda
zip -j lambda.zip bootstrap
rm -f bootstrap
echo "Built lambda.zip"
