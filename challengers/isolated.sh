#!/bin/bash
set -eu
cd ~/local-llm/tag-trial
export GOROOT=$PWD/go PATH=$PWD/go/bin:$PWD/bin:/opt/homebrew/bin:$PATH AWS_EC2_METADATA_DISABLED=true AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_CONFIG_FILE=/dev/null
n=$1; pkg=$2; mod=${3:-.}
src=$PWD/challengers/$n.test.go
gofmt -w "$src"
dest=$PWD/challengers/$n-isolated
cd "hermes-$n/$mod"
echo "{\"Replace\":{\"$PWD/$pkg/processor_test.go\":\"\",\"$PWD/$pkg/extra_limit_test.go\":\"$src\"}}" > "$dest.overlay"
go test -race -timeout 30s -overlay="$dest.overlay" -run '^TestCrossMessageLimit$' -v -count=3 "./$pkg" > "$dest.probe" 2>&1
