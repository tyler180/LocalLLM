# Qwen4 35B A3B at 128K with high reasoning

**6-bit high met the five-write limit. 8-bit high finished faster but exceeded it.** For routine coding, the earlier 6-bit low run remains the fastest completed run. The independent concurrency test below was applied only to the two high-reasoning projects.

| Weights | Effort | Wall time | Decode tok/s | Peak GiB | Generated tokens | Requests | Largest input |
|---|---|---:|---:|---:|---:|---:|---:|
| 6-bit | Low | 4m 43s | 329.2 | 31.69 | 90,195 | 41 | 97,268 |
| 6-bit | High | 15m 44s | 303.5 | 38.39 | 282,937 | 87 | 101,826 |
| 8-bit | Low | 6m 44s | 302.0 | 41.72 | 109,577 | 69 | 101,031 |
| 8-bit | High | 5m 53s | 292.2 | 40.64 | 91,552 | 58 | 97,181 |

The 6-bit high run took 11m 01s longer than low and generated 3.14 times as many tokens. Its first two requests accounted for 115,209 output tokens. The 8-bit high run took 51s less than low and generated 16% fewer tokens. With one run per setting, neither difference predicts typical performance.

## Independent check of concurrent writes

Five messages each requested tags for two distinct EC2 instances. Using each project's fake clients, I held writes open to expose overlap and measured simultaneous writes within one batch. Go test overlays added the checks without changing the submitted source. All three repetitions produced the same result.

- [6-bit test](limit6_test.go) and [log](limit6.log) · 5 concurrent writes, 10 total. Passed.
- [8-bit test](limit8_test.go) and [log](limit8.log) · 10 concurrent writes. Failed. The [handler](hermes-128high-8/internal/pipeline/pipeline.go) limits messages at line 116, then creates a separate pool per message at line 298. Its [own test](hermes-128high-8/internal/pipeline/pipeline_test.go) uses one instance per message. A single shared limit across writes would address this defect.
- [Reproduction script](probehigh.sh) runs on the Studio inside the original trial environment.

## Other checks

Both runs finished without intervention. I reran Go formatting, vet, race tests, five repeated race-test passes, Terraform formatting, backend-disabled initialization and validation. All passed. Both ZIP archives contained bootstrap and passed integrity checks. No live deployment or cloud integration was tested.

| High run | Go test functions | Terraform directories validated | Evidence |
|---|---:|---:|---|
| [6-bit project](hermes-128high-6/README.md) | 35 | 3 | [Checks](hermes-128high-6.verify) · [Repeats](hermes-128high-6.repeat) |
| [8-bit project](hermes-128high-8/README.md) | 45 | 2 | [Checks](hermes-128high-8.verify) · [Repeats](hermes-128high-8.repeat) |

## Setup

Same [prompt](tag-task.txt) and [prior low settings](128K-comparison.md), except effort. Hermes 1.1.1 and Splash 1.9.2 on the 96 GB Studio, DFlash2, text only, 131,072-token context, 100 turns, 20-minute ceiling. Fresh profiles and project directories. No timeouts. [Metrics](metrics.py) count all completed Splash requests, including compression. Wall time excludes server startup and independent checks. Memory is peak engine allocation, not total system use. The original 6-bit 64K endpoint was restored and verified.
