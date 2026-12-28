#!/bin/bash
cd ~/local-llm/tag-trial
export GOROOT=$PWD/go PATH=$PWD/go/bin:$PATH AWS_EC2_METADATA_DISABLED=true AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_CONFIG_FILE=/dev/null
for n in 6 8; do
 gofmt -w limit${n}_test.go
 echo "{\"Replace\":{\"$PWD/hermes-128high-$n/internal/pipeline/limit_test.go\":\"$PWD/limit${n}_test.go\"}}" > limit$n.json
 (cd hermes-128high-$n; go test -race -timeout 30s -overlay=../limit$n.json -run '^TestCrossMessageLimit$' -v -count=3 ./internal/pipeline) > limit$n.log 2>&1
done
