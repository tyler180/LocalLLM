#!/bin/bash
for m in mlx-community/Muse-Glimmer-1.5-30B-MLX-4bit meta-models/Muse-Glimmer-1.5-30B-assistant ornith-ai/Ornith-1.5-122B-MLX-4bit incoai/Ornith-1.5-122B-DFlash2; do
 echo "$m"
 ~/local-llm/qwen4/.venv/bin/hf download "$m" > "${m#*/}.fetch" 2>&1
 echo $?
done
