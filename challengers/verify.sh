#!/bin/bash
cd ~/local-llm/tag-trial
export GOROOT=$PWD/go PATH=$PWD/go/bin:$PWD/bin:/opt/homebrew/bin:$PATH AWS_EC2_METADATA_DISABLED=true AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_CONFIG_FILE=/dev/null CHECKPOINT_DISABLE=1
for name in "$@"; do
 [ -f "$name.end" ] || continue
 [ ! -f "$name.checked" ] || continue
 timeout 300 bash verify-trial.sh "$name" > "$name.verify" 2>&1
 echo "verify script exit=$?" >> "$name.verify"
 find "$name" -name go.mod -not -path '*/.terraform/*' | while read -r f; do
 (cd "$(dirname "$f")"; timeout 150 go test -race -timeout 60s -count=5 ./...; echo exit=$?)
 done > "$name.repeat" 2>&1
 find "$name" -name '*.zip' -not -path '*/.terraform/*' |while read -r f; do unzip -t "$f" |tail -5; done > "$name.zipcheck"
 touch "$name.checked"
done
