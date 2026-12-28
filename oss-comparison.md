# GPT-OSS-120B on the Studio
None of the three projects implemented tag writes. All three exited normally, passed vet, race testing including five repeats, and Terraform validation. Those checks exercised only what was supplied. Low and Medium also left files that gofmt would change.

| Effort | Elapsed | Output tokens | Decode tok/s | Peak sampled RSS (GiB) | Evidence |
|---|---:|---:|---:|---:|---|
| low | 1:10 | 4,889 | 115.5 | 61.83 | [log](hermes-oss-low.log) · [verify](hermes-oss-low.verify) · [repeat](hermes-oss-low.repeat) · [metrics](oss120/low.after) |
| medium | 3:59 | 18,348 | 105.9 | 61.88 | [log](hermes-oss-medium.log) · [verify](hermes-oss-medium.verify) · [repeat](hermes-oss-medium.repeat) · [metrics](oss120/medium.after) |
| high | 2:42 | 14,856 | 111.0 | 61.85 | [log](hermes-oss-high.log) · [verify](hermes-oss-high.verify) · [repeat](hermes-oss-high.repeat) · [metrics](oss120/high.after) |

- [Low](hermes-oss-low/main.go) line 103 leaves enforcement as a placeholder. Missing README and package.
- [Medium](hermes-oss-medium/lambda/main.go) lines 61–89 use region for account, assume tags missing and only log. ZIP integrity passed.
- [High](hermes-oss-high/main.go) lines 179–181 leave tagging as a TODO and return success. ZIP integrity passed.

## Comparison with [the earlier trials](four-comparison.md)

| Configuration | Complete | Mean successful time | Mean output across attempts |
|---|---:|---:|---:|
| Glimmer 4-bit Low | 5/5 | 2:12 | 22,096 |
| Glimmer 4-bit High | 5/5 | 4:49 | 45,542 |
| Qwen4 6-bit Low | 4/5 | 5:15 | 97,910 |
| Qwen4 6-bit High | 3/5 | 7:26 | 141,811 |

All 20 earlier projects contain both EC2 and RDS write calls outside test files. None of the three new projects does. [Source scan](oss120/write-calls.csv) checks presence only. No live AWS calls were needed. Earlier results used Splash. One trial per effort on llama.cpp cannot establish repeatability or isolate the effect of the model. Time to stop on incomplete runs is not time to a working solution.

## Setup
[Original task](tag-task.txt), [driver](oss120/run.py), [checks](challengers/verify.sh), [CSV](oss120/results.csv). Studio with 96 GiB, ggml-org GPT-OSS-120B MXFP4 GGUF, llama.cpp build 13368, one slot, 131,072 tokens and Q8_0 K/V cache. The [run log](oss120/run.log) records each rendered effort. Fresh Hermes profiles and projects, 100 turns, 20 minutes. Timings exclude load and verification. Decode rates use server token and generation-time counters. RSS sampled every three seconds is process memory and differs from Splash engine peak. The verified weights remain cached on the Studio.
