#!/bin/bash
set -eu
cd ~/local-llm/tag-trial
export GOROOT=$PWD/go PATH=$PWD/bin:$PWD/go/bin:$HOME/.local/bin:/opt/homebrew/bin:$PATH AWS_EC2_METADATA_DISABLED=true AWS_SHARED_CREDENTIALS_FILE=/dev/null AWS_CONFIG_FILE=/dev/null TF_IN_AUTOMATION=1 CHECKPOINT_DISABLE=1
name=$1-$2
port=18217
if [ "$2" = mlx ]; then port=18193; fi
url=http://127.0.0.1:$port/v1
model=mlx-community/Muse-Glimmer-1.5-30B-MLX-4bit
curl -fsS "$url/models" > "$name.models"
mkdir "$name"
cd "$name"
date +%s > ../$name.start
trap 'date +%s > ../$name.end' EXIT
if [ "$1" = hermes ]; then
hermes -p benchglimmermedium chat --reasoning medium --cli --oneshot --format stream-json --provider custom --base-url "$url" --api-key local -m "$model" -t terminal,file --max-turns 100 --query-file ../tag-task.txt
fi
