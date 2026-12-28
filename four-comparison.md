# Hermes + Splash at 128K | Four configurations
Glimmer Low was quickest and had the narrowest time range. Both Glimmer configurations passed five times. The tests measure project completion and offline checks. They do not establish equivalent production quality.

| Configuration | Passed | Mean successful | Median successful | Successful range | Sample SD | Mean all attempts | Mean output tokens | Mean tok/s | Mean peak GiB |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| glimmer-low | 5/5 | 2:12 | 2:18 | 1:44–2:31 | 18 s | 2:12 | 22,096 | 273.6 | 18.59 |
| glimmer-high | 5/5 | 4:49 | 4:26 | 3:36–7:24 | 93 s | 4:49 | 45,542 | 231.5 | 19.45 |
| qwen-low | 4/5 | 5:15 | 5:28 | 4:04–6:01 | 54 s | 6:03 | 97,910 | 321.1 | 32.37 |
| qwen-high | 3/5 | 7:26 | 7:15 | 5:34–9:28 | 117 s | 8:15 | 141,811 | 318.3 | 34.41 |

## Exceptions

- Qwen4 High 1 reached the turn limit. Terraform rejected aws_lambda_concurrency in the module and example. The README was missing.
- Qwen4 High 4 stopped during Hermes context compression before producing Terraform. Qwen4 Low 4 encountered the same error and left only Terraform versions and variables.
- Glimmer Low 5 supplied a build script. Its [independent rebuild](hermes-series5-glimmer-low.rebuild) produced a valid ZIP outside the timed run. Qwen4 Low 5 delegated ZIP creation to Terraform. Its Linux binary was present, but the final ZIP was untested.
- Glimmer High 1 includes a 180-second command timeout.

## Method

Five runs per configuration across two alternating batches. [Earlier batch](challengers/series.py) paired Glimmer High with Qwen4 Low. [New batch](challengers/cross.py) paired Qwen4 High with Glimmer Low. Same [task](tag-task.txt), Mac Studio, 131,072 context, fresh profiles and projects, shared caches, 100 turns and 20 minutes. No single-run pilots included. The fixed order and different sessions limit causal conclusions.

Muse Glimmer 1.5 30B 4-bit and Qwen4 35B A3B 6-bit were served locally. Timing excludes model load and external verification. Resource averages include failed runs and auxiliary engine calls. Memory is engine peak per run. Passing requires agent completion, project deliverables, Go formatting, vet, race tests with five repeats and Terraform formatting, initialization and validation. Each project supplies its own tests. No common behavioral probes or live AWS deployment were performed across the series.

[Metrics](four_metrics.py) · [CSV](four.csv) · [Verification](challengers/verify.sh)

| Trial | Elapsed | Output tokens | tok/s | GiB | Checks | Logs |
|---|---:|---:|---:|---:|---|---|
| [glimmer-low 1](hermes-series1-glimmer-low/) | 2:31 | 21,673 | 270.3 | 18.58 | Pass | [log](hermes-series1-glimmer-low.log) · [verify](hermes-series1-glimmer-low.verify) · [repeat](hermes-series1-glimmer-low.repeat) · [server](hermes-series1-glimmer-low.server) |
| [glimmer-low 2](hermes-series2-glimmer-low/) | 2:03 | 22,257 | 273.3 | 18.55 | Pass | [log](hermes-series2-glimmer-low.log) · [verify](hermes-series2-glimmer-low.verify) · [repeat](hermes-series2-glimmer-low.repeat) · [server](hermes-series2-glimmer-low.server) |
| [glimmer-low 3](hermes-series3-glimmer-low/) | 2:22 | 22,576 | 273.4 | 18.7 | Pass | [log](hermes-series3-glimmer-low.log) · [verify](hermes-series3-glimmer-low.verify) · [repeat](hermes-series3-glimmer-low.repeat) · [server](hermes-series3-glimmer-low.server) |
| [glimmer-low 4](hermes-series4-glimmer-low/) | 1:44 | 20,648 | 277.0 | 18.4 | Pass | [log](hermes-series4-glimmer-low.log) · [verify](hermes-series4-glimmer-low.verify) · [repeat](hermes-series4-glimmer-low.repeat) · [server](hermes-series4-glimmer-low.server) |
| [glimmer-low 5](hermes-series5-glimmer-low/) | 2:18 | 23,328 | 274.2 | 18.74 | Pass after independent build | [log](hermes-series5-glimmer-low.log) · [verify](hermes-series5-glimmer-low.verify) · [repeat](hermes-series5-glimmer-low.repeat) · [server](hermes-series5-glimmer-low.server) |
| [glimmer-high 1](hermes-series1-glimmer-high/) | 7:24 | 48,322 | 243.2 | 19.9 | Pass | [log](hermes-series1-glimmer-high.log) · [verify](hermes-series1-glimmer-high.verify) · [repeat](hermes-series1-glimmer-high.repeat) · [server](hermes-series1-glimmer-high.server) |
| [glimmer-high 2](hermes-series2-glimmer-high/) | 3:39 | 38,527 | 222.4 | 18.98 | Pass | [log](hermes-series2-glimmer-high.log) · [verify](hermes-series2-glimmer-high.verify) · [repeat](hermes-series2-glimmer-high.repeat) · [server](hermes-series2-glimmer-high.server) |
| [glimmer-high 3](hermes-series3-glimmer-high/) | 4:58 | 53,462 | 225.6 | 19.55 | Pass | [log](hermes-series3-glimmer-high.log) · [verify](hermes-series3-glimmer-high.verify) · [repeat](hermes-series3-glimmer-high.repeat) · [server](hermes-series3-glimmer-high.server) |
| [glimmer-high 4](hermes-series4-glimmer-high/) | 4:26 | 48,687 | 242.2 | 19.72 | Pass | [log](hermes-series4-glimmer-high.log) · [verify](hermes-series4-glimmer-high.verify) · [repeat](hermes-series4-glimmer-high.repeat) · [server](hermes-series4-glimmer-high.server) |
| [glimmer-high 5](hermes-series5-glimmer-high/) | 3:36 | 38,713 | 224.3 | 19.12 | Pass | [log](hermes-series5-glimmer-high.log) · [verify](hermes-series5-glimmer-high.verify) · [repeat](hermes-series5-glimmer-high.repeat) · [server](hermes-series5-glimmer-high.server) |
| [qwen-low 1](hermes-series1-qwen-low/) | 4:04 | 69,968 | 338.6 | 31.51 | Pass | [log](hermes-series1-qwen-low.log) · [verify](hermes-series1-qwen-low.verify) · [repeat](hermes-series1-qwen-low.repeat) · [server](hermes-series1-qwen-low.server) |
| [qwen-low 2](hermes-series2-qwen-low/) | 5:53 | 94,183 | 320.7 | 32.84 | Pass | [log](hermes-series2-qwen-low.log) · [verify](hermes-series2-qwen-low.verify) · [repeat](hermes-series2-qwen-low.repeat) · [server](hermes-series2-qwen-low.server) |
| [qwen-low 3](hermes-series3-qwen-low/) | 6:01 | 89,791 | 325.9 | 32.4 | Pass | [log](hermes-series3-qwen-low.log) · [verify](hermes-series3-qwen-low.verify) · [repeat](hermes-series3-qwen-low.repeat) · [server](hermes-series3-qwen-low.server) |
| [qwen-low 4](hermes-series4-qwen-low/) | 9:14 | 160,473 | 288.2 | 32.87 | README, ZIP absent or invalid, no Terraform resources, agent error | [log](hermes-series4-qwen-low.log) · [verify](hermes-series4-qwen-low.verify) · [repeat](hermes-series4-qwen-low.repeat) · [server](hermes-series4-qwen-low.server) |
| [qwen-low 5](hermes-series5-qwen-low/) | 5:03 | 75,137 | 331.9 | 32.21 | ZIP deferred to Terraform | [log](hermes-series5-qwen-low.log) · [verify](hermes-series5-qwen-low.verify) · [repeat](hermes-series5-qwen-low.repeat) · [server](hermes-series5-qwen-low.server) |
| [qwen-high 1](hermes-series1-qwen-high/) | 5:26 | 87,463 | 344.9 | 34.1 | README, check, agent error | [log](hermes-series1-qwen-high.log) · [verify](hermes-series1-qwen-high.verify) · [repeat](hermes-series1-qwen-high.repeat) · [server](hermes-series1-qwen-high.server) |
| [qwen-high 2](hermes-series2-qwen-high/) | 9:28 | 175,726 | 320.0 | 36.51 | Pass | [log](hermes-series2-qwen-high.log) · [verify](hermes-series2-qwen-high.verify) · [repeat](hermes-series2-qwen-high.repeat) · [server](hermes-series2-qwen-high.server) |
| [qwen-high 3](hermes-series3-qwen-high/) | 7:15 | 123,595 | 322.7 | 34.97 | Pass | [log](hermes-series3-qwen-high.log) · [verify](hermes-series3-qwen-high.verify) · [repeat](hermes-series3-qwen-high.repeat) · [server](hermes-series3-qwen-high.server) |
| [qwen-high 4](hermes-series4-qwen-high/) | 13:34 | 232,904 | 291.8 | 33.52 | terraform validate, .tf, README, ZIP absent or invalid, no Terraform resources, agent error | [log](hermes-series4-qwen-high.log) · [verify](hermes-series4-qwen-high.verify) · [repeat](hermes-series4-qwen-high.repeat) · [server](hermes-series4-qwen-high.server) |
| [qwen-high 5](hermes-series5-qwen-high/) | 5:34 | 89,365 | 312.0 | 32.95 | Pass | [log](hermes-series5-qwen-high.log) · [verify](hermes-series5-qwen-high.verify) · [repeat](hermes-series5-qwen-high.repeat) · [server](hermes-series5-qwen-high.server) |
