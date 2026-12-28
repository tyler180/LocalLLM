# Five paired trials at 128K
Glimmer high finished 5/5 and Qwen4 low finished 4/5. Glimmer was quicker in three of four pairs where both finished. Qwen4 had less variation among completed projects. The sample is small and each pair ran in the same order.

| Pair | Model | Time | Output tokens | Decode tok/s | Peak GiB | Offline checks | Evidence |
|---|---|---:|---:|---:|---:|---|---|
| 1 | [glimmer](hermes-series1-glimmer-high/) | 7:24 | 48,322 | 243.2 | 19.9 | Pass | [log](hermes-series1-glimmer-high.log) · [verify](hermes-series1-glimmer-high.verify) · [repeat](hermes-series1-glimmer-high.repeat) · [server](hermes-series1-glimmer-high.server) |
| 1 | [qwen](hermes-series1-qwen-low/) | 4:04 | 69,968 | 338.6 | 31.51 | Pass | [log](hermes-series1-qwen-low.log) · [verify](hermes-series1-qwen-low.verify) · [repeat](hermes-series1-qwen-low.repeat) · [server](hermes-series1-qwen-low.server) |
| 2 | [glimmer](hermes-series2-glimmer-high/) | 3:39 | 38,527 | 222.4 | 18.98 | Pass | [log](hermes-series2-glimmer-high.log) · [verify](hermes-series2-glimmer-high.verify) · [repeat](hermes-series2-glimmer-high.repeat) · [server](hermes-series2-glimmer-high.server) |
| 2 | [qwen](hermes-series2-qwen-low/) | 5:53 | 94,183 | 320.7 | 32.84 | Pass | [log](hermes-series2-qwen-low.log) · [verify](hermes-series2-qwen-low.verify) · [repeat](hermes-series2-qwen-low.repeat) · [server](hermes-series2-qwen-low.server) |
| 3 | [glimmer](hermes-series3-glimmer-high/) | 4:58 | 53,462 | 225.6 | 19.55 | Pass | [log](hermes-series3-glimmer-high.log) · [verify](hermes-series3-glimmer-high.verify) · [repeat](hermes-series3-glimmer-high.repeat) · [server](hermes-series3-glimmer-high.server) |
| 3 | [qwen](hermes-series3-qwen-low/) | 6:01 | 89,791 | 325.9 | 32.4 | Pass | [log](hermes-series3-qwen-low.log) · [verify](hermes-series3-qwen-low.verify) · [repeat](hermes-series3-qwen-low.repeat) · [server](hermes-series3-qwen-low.server) |
| 4 | [glimmer](hermes-series4-glimmer-high/) | 4:26 | 48,687 | 242.2 | 19.72 | Pass | [log](hermes-series4-glimmer-high.log) · [verify](hermes-series4-glimmer-high.verify) · [repeat](hermes-series4-glimmer-high.repeat) · [server](hermes-series4-glimmer-high.server) |
| 4 | [qwen](hermes-series4-qwen-low/) | 9:14 | 160,473 | 288.2 | 32.87 | README, ZIP absent or invalid, no Terraform resources, agent error | [log](hermes-series4-qwen-low.log) · [verify](hermes-series4-qwen-low.verify) · [repeat](hermes-series4-qwen-low.repeat) · [server](hermes-series4-qwen-low.server) |
| 5 | [glimmer](hermes-series5-glimmer-high/) | 3:36 | 38,713 | 224.3 | 19.12 | Pass | [log](hermes-series5-glimmer-high.log) · [verify](hermes-series5-glimmer-high.verify) · [repeat](hermes-series5-glimmer-high.repeat) · [server](hermes-series5-glimmer-high.server) |
| 5 | [qwen](hermes-series5-qwen-low/) | 5:03 | 75,137 | 331.9 | 32.21 | ZIP deferred to Terraform | [log](hermes-series5-qwen-low.log) · [verify](hermes-series5-qwen-low.verify) · [repeat](hermes-series5-qwen-low.repeat) · [server](hermes-series5-qwen-low.server) |

## Timing and reliability

| Sample | Mean | Median | Range | Sample standard deviation |
|---|---:|---:|---:|---:|
| Glimmer, all completed | 4:49 | 4:26 | 3:36–7:24 | 93 s |
| Qwen4, completed only | 5:15 | 5:28 | 4:04–6:01 | 54 s |
| Qwen4, all attempts | 6:03 | 5:53 | 4:04–9:14 | 117 s |

Glimmer 1 included a 180-second terminal timeout during a Terraform plugin search. Qwen4 4 exited during Hermes context compression. Its Go tests and Terraform validation passed on an incomplete project with no Terraform resources or README. Qwen4 5 built an ARM64 Linux bootstrap and delegates ZIP creation to [Terraform](hermes-series5-qwen-low/modules/tag-compliance/main.tf). That ZIP was not exercised. Eight other ZIPs passed integrity checks.

## Method and limits

[Original task](tag-task.txt) · [Driver](challengers/series.py) · [Verification](challengers/verify.sh) · [Metrics](series_metrics.py) · [CSV](series.csv)

Ten fresh runs on the Studio, alternating Muse Glimmer 1.5 30B MLX 4-bit high and Qwen4 35B A3B 6-bit low. Each used Hermes + Splash, 131,072 context, separate profiles, sessions, server processes and directories, shared dependency caches, 100 turns and 20 minutes. No earlier trials included. Elapsed time includes tool waits and excludes model loading and independent checks. Output and weighted decode rates include auxiliary requests such as compression, which can omit the effort flag. Peak memory is Splash engine usage.

Checks included gofmt, vet, generated Go tests under the race detector plus five repeats, Terraform formatting, init without backend and validation, and inspection of deliverables. All ten passed the executable Go and Terraform checks. Completion requires a finished agent run and project artifacts. Generated tests vary. No custom multi-message overlays from the prior comparison were rerun, and no live AWS deployment was tested. These results measure workflow completion and timing, not full functional correctness.
