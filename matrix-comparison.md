# Hermes at 128K on the Studio | oMLX and Splash

Splash finished faster at each matched setting. Keep Glimmer Low on Splash as the daily default. Review role handling and deployment files separately from the automated checks.

| Model and effort | Backend | Passed | Mean pass | Median pass | Pass range | Mean all attempts | Mean output | Mean tok/s |
|---|---|---:|---:|---:|---:|---:|---:|---:|
| glimmer-low | Splash | 5/5 | 2:12 | 2:18 | 1:44–2:31 | 2:12 | 22,096 | 273.6 |
| glimmer-low | oMLX | 5/5 | 7:05 | 7:45 | 5:32–8:23 | 7:05 | 19,681 | 55.3 |
| glimmer-high | Splash | 5/5 | 4:49 | 4:26 | 3:36–7:24 | 4:49 | 45,542 | 231.5 |
| glimmer-high | oMLX | 5/5 | 16:09 | 16:54 | 14:03–18:00 | 16:09 | 45,304 | 53.6 |
| qwen-low | Splash | 4/5 | 5:15 | 5:28 | 4:04–6:01 | 6:03 | 97,910 | 321.1 |
| qwen-low | oMLX | 4/5 | 11:44 | 11:38 | 9:46–13:53 | 13:23 | 90,148 | 161.0 |
| qwen-high | Splash | 3/5 | 7:26 | 7:15 | 5:34–9:28 | 8:15 | 141,811 | 318.3 |
| qwen-high | oMLX | 3/5 | 16:48 | 17:00 | 13:59–19:25 | 16:46 | 140,958 | 160.4 |

## What passed and what failed

The pass count uses the [earlier offline checks](four-comparison.md). It does not certify deployment readiness. Two Glimmer Low projects passed those checks but lacked required functionality.

- [Glimmer Low 2](hermes-matrix2-glimmer-low/cmd/lambda/main.go) creates clients with the default credentials. The role-assumption helper is unused.
- [Glimmer Low 4](hermes-matrix4-glimmer-low/cmd/lambda/main.go) connects the Lambda handler to a placeholder tagger. Its documented packaging command also places bootstrap in a subdirectory.
- [Qwen4 High 3](hermes-matrix3-qwen-high.repeat) counted two successes and 18 duplicates instead of 1 and 19 on a repeat, despite passing the first test.
- [Qwen4 Low 4](hermes-matrix4-qwen-low.verify) hit the 20-minute cutoff after two 300-second terminal timeouts. Terraform rejected a resource type.
- [Qwen4 High 4](hermes-matrix4-qwen-high.log) stopped on a Hermes context-compression error with an empty project.

## Method

Five independent trials per configuration using [the original task](tag-task.txt), 131,072 tokens, 100 turns and a 20-minute deadline. Fresh profiles, processes and project directories. The [oMLX 0.8.9 driver](matrix/run.py) rotated configuration order. Earlier [Splash 1.9.2 results](four.csv) used separate alternating batches. No single-run pilots included. The same cached Glimmer 1.5 30B 4-bit and Qwen4 35B A3B 6-bit checkpoints were used. Both received text only. oMLX auto-selected Glimmer's VLM engine and Qwen4's text engine. Splash used its text-only configuration. These are the observed stacks with their own optimizations and token accounting.

Timed from Hermes launch to exit including tool waits and any concurrent oMLX preload, excluding independent checks. Splash finished loading before timing. Per-run generation rates exclude prefill and are averaged across all attempts. The [verification script](challengers/verify.sh) runs formatting, vet, Go race tests including five repeats, Terraform checks and ZIP integrity. For projects with build instructions, independent packaging evidence is linked below. Qwen4 Low 1 supplied a Linux bootstrap and deferred ZIP creation to Terraform. No live AWS tests or common behavioral test suite. Five attempts each give limited evidence about long-run reliability.

[New CSV](matrix.csv) · [Scoring script](matrix_metrics.py)

| oMLX project | Time | Output tokens | tok/s | Offline result | Evidence |
|---|---:|---:|---:|---|---|
| [glimmer-low 1](hermes-matrix1-glimmer-low/) | 7:45 | 21,586 | 55.0 | Pass | [verify](hermes-matrix1-glimmer-low.verify) · [repeat](hermes-matrix1-glimmer-low.repeat) · [stats](hermes-matrix1-glimmer-low.stats) · [server](hermes-matrix1-glimmer-low.server) |
| [glimmer-low 2](hermes-matrix2-glimmer-low/) | 7:54 | 20,781 | 55.0 | Pass with role wiring gap | [verify](hermes-matrix2-glimmer-low.verify) · [repeat](hermes-matrix2-glimmer-low.repeat) · [stats](hermes-matrix2-glimmer-low.stats) · [server](hermes-matrix2-glimmer-low.server) |
| [glimmer-low 3](hermes-matrix3-glimmer-low/) | 5:49 | 16,433 | 55.6 | Pass | [verify](hermes-matrix3-glimmer-low.verify) · [repeat](hermes-matrix3-glimmer-low.repeat) · [stats](hermes-matrix3-glimmer-low.stats) · [server](hermes-matrix3-glimmer-low.server) |
| [glimmer-low 4](hermes-matrix4-glimmer-low/) | 5:32 | 15,758 | 55.7 | Pass with placeholder handler | [verify](hermes-matrix4-glimmer-low.verify) · [repeat](hermes-matrix4-glimmer-low.repeat) · [stats](hermes-matrix4-glimmer-low.stats) · [server](hermes-matrix4-glimmer-low.server) · [rebuild](hermes-matrix4-glimmer-low.rebuild) |
| [glimmer-low 5](hermes-matrix5-glimmer-low/) | 8:23 | 23,847 | 55.0 | Pass | [verify](hermes-matrix5-glimmer-low.verify) · [repeat](hermes-matrix5-glimmer-low.repeat) · [stats](hermes-matrix5-glimmer-low.stats) · [server](hermes-matrix5-glimmer-low.server) · [rebuild](hermes-matrix5-glimmer-low.rebuild) |
| [glimmer-high 1](hermes-matrix1-glimmer-high/) | 16:54 | 47,773 | 53.8 | Pass | [verify](hermes-matrix1-glimmer-high.verify) · [repeat](hermes-matrix1-glimmer-high.repeat) · [stats](hermes-matrix1-glimmer-high.stats) · [server](hermes-matrix1-glimmer-high.server) · [rebuild](hermes-matrix1-glimmer-high.rebuild) |
| [glimmer-high 2](hermes-matrix2-glimmer-high/) | 18:00 | 46,198 | 53.3 | Pass | [verify](hermes-matrix2-glimmer-high.verify) · [repeat](hermes-matrix2-glimmer-high.repeat) · [stats](hermes-matrix2-glimmer-high.stats) · [server](hermes-matrix2-glimmer-high.server) |
| [glimmer-high 3](hermes-matrix3-glimmer-high/) | 14:03 | 40,722 | 53.7 | Pass | [verify](hermes-matrix3-glimmer-high.verify) · [repeat](hermes-matrix3-glimmer-high.repeat) · [stats](hermes-matrix3-glimmer-high.stats) · [server](hermes-matrix3-glimmer-high.server) |
| [glimmer-high 4](hermes-matrix4-glimmer-high/) | 14:52 | 42,179 | 53.7 | Pass | [verify](hermes-matrix4-glimmer-high.verify) · [repeat](hermes-matrix4-glimmer-high.repeat) · [stats](hermes-matrix4-glimmer-high.stats) · [server](hermes-matrix4-glimmer-high.server) |
| [glimmer-high 5](hermes-matrix5-glimmer-high/) | 16:54 | 49,650 | 53.6 | Pass | [verify](hermes-matrix5-glimmer-high.verify) · [repeat](hermes-matrix5-glimmer-high.repeat) · [stats](hermes-matrix5-glimmer-high.stats) · [server](hermes-matrix5-glimmer-high.server) |
| [qwen-low 1](hermes-matrix1-qwen-low/) | 13:53 | 118,802 | 162.8 | Pass | [verify](hermes-matrix1-qwen-low.verify) · [repeat](hermes-matrix1-qwen-low.repeat) · [stats](hermes-matrix1-qwen-low.stats) · [server](hermes-matrix1-qwen-low.server) · [rebuild](hermes-matrix1-qwen-low.rebuild) |
| [qwen-low 2](hermes-matrix2-qwen-low/) | 9:46 | 71,070 | 160.6 | Pass | [verify](hermes-matrix2-qwen-low.verify) · [repeat](hermes-matrix2-qwen-low.repeat) · [stats](hermes-matrix2-qwen-low.stats) · [server](hermes-matrix2-qwen-low.server) |
| [qwen-low 3](hermes-matrix3-qwen-low/) | 10:12 | 77,875 | 160.4 | Pass | [verify](hermes-matrix3-qwen-low.verify) · [repeat](hermes-matrix3-qwen-low.repeat) · [stats](hermes-matrix3-qwen-low.stats) · [server](hermes-matrix3-qwen-low.server) |
| [qwen-low 4](hermes-matrix4-qwen-low/) | 20:02 | 76,943 | 162.0 | Timeout, invalid Terraform | [verify](hermes-matrix4-qwen-low.verify) · [repeat](hermes-matrix4-qwen-low.repeat) · [stats](hermes-matrix4-qwen-low.stats) · [server](hermes-matrix4-qwen-low.server) |
| [qwen-low 5](hermes-matrix5-qwen-low/) | 13:03 | 106,049 | 159.3 | Pass | [verify](hermes-matrix5-qwen-low.verify) · [repeat](hermes-matrix5-qwen-low.repeat) · [stats](hermes-matrix5-qwen-low.stats) · [server](hermes-matrix5-qwen-low.server) |
| [qwen-high 1](hermes-matrix1-qwen-high/) | 17:00 | 148,231 | 162.8 | Pass | [verify](hermes-matrix1-qwen-high.verify) · [repeat](hermes-matrix1-qwen-high.repeat) · [stats](hermes-matrix1-qwen-high.stats) · [server](hermes-matrix1-qwen-high.server) |
| [qwen-high 2](hermes-matrix2-qwen-high/) | 13:59 | 115,139 | 160.6 | Pass | [verify](hermes-matrix2-qwen-high.verify) · [repeat](hermes-matrix2-qwen-high.repeat) · [stats](hermes-matrix2-qwen-high.stats) · [server](hermes-matrix2-qwen-high.server) |
| [qwen-high 3](hermes-matrix3-qwen-high/) | 17:32 | 134,860 | 158.6 | Duplicate test failed | [verify](hermes-matrix3-qwen-high.verify) · [repeat](hermes-matrix3-qwen-high.repeat) · [stats](hermes-matrix3-qwen-high.stats) · [server](hermes-matrix3-qwen-high.server) |
| [qwen-high 4](hermes-matrix4-qwen-high.log) | 15:55 | 143,836 | 158.1 | Compression error | [verify](hermes-matrix4-qwen-high.verify) · [repeat](hermes-matrix4-qwen-high.repeat) · [stats](hermes-matrix4-qwen-high.stats) · [server](hermes-matrix4-qwen-high.server) |
| [qwen-high 5](hermes-matrix5-qwen-high/) | 19:25 | 162,722 | 161.8 | Pass | [verify](hermes-matrix5-qwen-high.verify) · [repeat](hermes-matrix5-qwen-high.repeat) · [stats](hermes-matrix5-qwen-high.stats) · [server](hermes-matrix5-qwen-high.server) |
