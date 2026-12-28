# Qwen4 35B A3B at 128K with Hermes and Splash

Both models finished the [AWS tagging task](tag-task.txt) without manual intervention. **6-bit at 128K is the better default for this workload.** It finished 121 seconds sooner and used 10 GiB less peak engine memory. One run per model cannot establish a general quality ranking.

| Measure | 6-bit | 8-bit |
|---|---:|---:|
| Wall time | 4m 43s | 6m 44s |
| Decode tokens/s | 329.2 | 302.0 |
| Peak engine memory, GiB | 31.69 | 41.72 |
| Largest request input | 97,268 | 101,031 |
| Completed model requests | 41 | 69 |
| Input tokens including cached history | 2,618,917 | 4,279,962 |
| Generated tokens including auxiliary calls | 90,195 | 109,577 |
| Go test functions | 43 | 48 |
| Terraform directories validated | 2 of 2 | 6 of 6 |

## Verification

Both projects passed independent Go formatting, vet, race tests, five repeated race runs, Terraform formatting, backend-disabled initialization and validation. Both ZIP archives passed integrity checks and contained bootstrap. The agents wrote their own tests. Counts reflect different code organization and do not measure coverage. There was no deployment or live AWS integration test.

- **6-bit** · [Project](hermes-128-6/README.md) · [Checks](hermes-128-6.verify) · [Repeated tests](hermes-128-6.repeat)
- **8-bit** · [Project](hermes-128-8/README.md) · [Checks](hermes-128-8.verify) · [Repeated tests](hermes-128-8.repeat)

Both implementations read current tags before applying changes, addressing a weakness in the 64K 6-bit result. Both include conflict, duplicate and mixed-batch tests. The 8-bit agent used its profile scratch directory for two Terraform schema probes after an inline command was blocked. That exceeded the prompt's project-only write boundary.

## Comparison to 64K

The [earlier 64K trials](8bit-comparison.md) took 5m 38s for a successful 6-bit run. Both 8-bit attempts stopped during compression. At 128K, both models used more than 65,536 input tokens on individual requests, completed context compression and finished the task. The difference is encouraging but does not isolate the effect of context size from run variability or warmed caches.

Same Studio, Hermes 1.1.1, Splash 1.9.2, DFlash2, language-only mode, low reasoning, 100-turn limit and separate clean working directories. The 20-minute ceiling did not affect either result. Both finished within the previous nine-minute limit. [Metrics](metrics.py) use engine-reported decode rates weighted by decode time. Wall time excludes engine loading and independent checks. Studio originals and archives remain in ~/local-llm/tag-trial. The original 6-bit 64K server was restored.
