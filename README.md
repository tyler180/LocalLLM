# Local LLM coding benchmarks

How well can a local coding agent build a multi-account AWS tagging pipeline? Each run used the [same prompt](tag-task.txt) to build a Go Lambda, reusable Terraform, offline tests and operating instructions on a Mac Studio with 96 GB of unified memory.

**Qwen4 35B A3B 6-bit at 128K with low reasoning remains the default for this task.** It passed the offline checks in 4m 43s. Glimmer with high reasoning also passed, finishing 29 seconds faster and using 12.08 GiB less peak engine memory. It’s the strongest candidate for a repeat trial, though its generated AWS client could reuse expired credentials.

## Selected 128K results

| Model | Reasoning | Elapsed | Peak engine memory | Offline findings |
|---|---|---:|---:|---|
| Glimmer | High | 4m 14s | 19.61 GiB | Passed checks. Credential refresh needs review. |
| Qwen4 6-bit | Low | 4m 43s | 31.69 GiB | Passed checks, including the five-write limit. |
| Qwen4 8-bit | Low | 6m 44s | 41.72 GiB | Passed checks, using about 10 GiB more than 6-bit low. |
| Qwen4 6-bit | High | 15m 44s | 38.39 GiB | Passed checks. Took 11m 01s longer than 6-bit low. |
| Qwen4 8-bit | High | 5m 53s | 40.64 GiB | Reached 10 concurrent writes against a limit of five. |
| Ornith | Four repeats | 7m 10s–11m 32s | 75.45 GiB | All four reached the turn limit without completing Terraform. |

The fastest runs exposed why independent tests matter. Glimmer low finished in 2m 28s but failed a mixed-batch test. Glimmer medium finished in 2m 19s and passed its own tests, yet wrote no tags when given a realistic EC2 event.

## Detailed comparisons

- [Glimmer, Ornith and Qwen4 at 128K](model-comparison.md) covers all 12 runs, verification logs and defects missed by generated tests. Ornith used the same prompt template at every requested reasoning level.
- [Qwen4 6-bit vs. 8-bit at 64K](8bit-comparison.md) documents the two 8-bit runs that stopped during context compression.
- [Qwen4 6-bit vs. 8-bit at 128K](128K-comparison.md) compares time, memory and generated code after both low-reasoning runs completed.
- [Qwen4 low vs. high reasoning at 128K](128K-high-comparison.md) explains how a batch of five messages targeting ten instances exposed the concurrency bug.

## How to read the results

The runs used Hermes 1.1.1, Splash 1.9.2 and DFlash2 in text-only mode. [Elapsed time](metrics.py) excludes model loading and independent verification. Peak memory measures engine allocation only.

Most configurations ran once on one task. Cache state and run-to-run variation can affect the timings. Verification used local checks and fake AWS clients. No infrastructure was deployed or tested against live AWS services.
