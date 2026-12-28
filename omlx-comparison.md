# GPT-OSS-120B with Hermes at 128K
Neither backend completed the AWS tagging task. High on oMLX was the only GPT-OSS project to include EC2 and RDS writes. It did not finish the deployment or tests.

| Effort | oMLX elapsed | Output | tok/s | llama.cpp elapsed | Output | tok/s | oMLX evidence |
|---|---:|---:|---:|---:|---:|---:|---|
| low | 0:39 | 1,339 | 112.4 | 1:10 | 4,889 | 115.5 | [verify](hermes-omlx-low.verify) · [repeat](hermes-omlx-low.repeat) · [server](hermes-omlx-low.server) · [stats](omlx/low.stats) |
| medium | 3:15 | 14,989 | 108.0 | 3:59 | 18,348 | 105.9 | [verify](hermes-omlx-medium.verify) · [repeat](hermes-omlx-medium.repeat) · [server](hermes-omlx-medium.server) · [stats](omlx/medium.stats) |
| high | 20:01 | 102,361 | 91.3 | 2:42 | 14,856 | 111.0 | [verify](hermes-omlx-high.verify) · [repeat](hermes-omlx-high.repeat) · [server](hermes-omlx-high.server) · [stats](omlx/high.stats) |

- [Low](hermes-omlx-low/main.go) failed compilation because of conflicting types imports and unused imports. No Terraform or tests.
- [Medium](hermes-omlx-medium/lambda/main.go) passed repeated race tests and ZIP integrity. Tag enforcement was a placeholder. Terraform rejected duplicate Lambda resources.
- [High](hermes-omlx-high/main.go) passed vet and contained SDK write calls but lacked cross-account role assumption, tests, Terraform and README. The 20-minute deadline stopped it. Three malformed tool calls were dropped, including two write_file calls. The impact on completion is uncertain.

## Reference runs
[Prior Splash series](four-comparison.md) with five trials each. Glimmer Low passed 5/5 averaging 2:12, Glimmer High 5/5 averaging 4:49, Qwen4 Low 4/5 averaging 5:15 and Qwen4 High 3/5 averaging 7:26. Means include only completions. [Prior llama.cpp series](oss-comparison.md) and oMLX each ran once per effort. Elapsed times on failures measure time spent, not time to a working project.

## Method
[Original task](tag-task.txt), [driver](omlx/run.py), [checks](challengers/verify.sh), [CSV](omlx/results.csv). Installed oMLX 0.8.9, mlx-community/gpt-oss-120b-MXFP4-Q4, 131,072 context, Harmony, effort pinned in the model template and requested by Hermes. Independent sessions and server processes, 100 turns and 1,200 seconds, offline verification. oMLX loaded weights on the first request, adding about 10–11 seconds within the budget. llama.cpp had preloaded GGUF weights. Output and generation rates use each backend's own counters. Model format, caching and timing differ. No live AWS validation.

## Studio cleanup
Removed 134,882,830,452 bytes of exclusive Ornith model and draft blobs plus the old GPT-OSS GGUF combined. [Removal log](omlx/removed.log). Kept the GPT-OSS MLX checkpoint, Glimmer and Qwen4. Cleared temporary trial caches. Restored Glimmer 4-bit Low 128K and verified via Hermes.
