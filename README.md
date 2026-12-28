# Local LLM coding benchmarks

How well can a local coding agent build a multi-account AWS tagging pipeline? Each run used the [same prompt](tag-task.txt) to build a Go Lambda, reusable Terraform, offline tests and operating instructions on a Mac Studio with 96 GB of unified memory.

**Muse Glimmer 1.5 30B 4-bit with low reasoning was fastest in the repeated trials.** It passed all five runs with a median time of 2m 18s. Even its slowest run (2m 31s) finished before the fastest successful run from any other configuration (3m 36s).

## Backend comparisons at 128K

- [Splash vs. oMLX across 40 trials](matrix-comparison.md) pairs 20 new oMLX runs with the 20 Splash runs below. Pass counts matched at each setting. Splash had a shorter median time for every configuration. Glimmer low passed 5/5 on each backend, with medians of 2m 18s on Splash and 7m 45s on oMLX. Two oMLX passes missed required role handling or tagging logic.
- GPT-OSS-120B completed none of six attempts. On [llama.cpp](oss-comparison.md), all three projects omitted tag writes. On [oMLX](omlx-comparison.md), high reasoning produced write calls but reached the time limit without tests or Terraform.

The backends used different loading schedules and engine settings. The oMLX timer included any overlapping model preload, while Splash loaded before timing began.

## Repeated Splash trials at 128K

| Model | Reasoning | Passed | Median time | Time range | Mean peak memory |
|---|---|---:|---:|---:|---:|
| Glimmer 4-bit | Low | 5/5 | 2m 18s | 1m 44s–2m 31s | 18.59 GiB |
| Glimmer 4-bit | High | 5/5 | 4m 26s | 3m 36s–7m 24s | 19.45 GiB |
| Qwen4 35B A3B 6-bit | Low | 4/5 | 5m 28s | 4m 04s–6m 01s | 32.37 GiB |
| Qwen4 35B A3B 6-bit | High | 3/5 | 7m 15s | 5m 34s–9m 28s | 34.41 GiB |

Times cover successful runs. Memory averages include all attempts. Two Qwen4 runs stopped during context compression. A third reached the turn limit with invalid Terraform. Glimmer low’s fifth run passed after an independent ZIP build outside the timer. Qwen4 low’s fifth run deferred ZIP creation to Terraform, so that ZIP went untested.

Each project supplied its own Go tests. Verification included formatting, vet, repeated race tests and Terraform validation. The series used no shared behavioral tests, so a pass tells us more about project completion than how the code handles real events.

[All 20 trials and logs](four-comparison.md) · [Raw results (CSV)](four.csv) · [First 10 trials in paired order](series-comparison.md)

## Earlier 128K pilots

These single runs are separate from the 20 trials above. Independent tests exposed defects that the generated tests missed.

| Model | Reasoning | Elapsed | Peak engine memory | Offline findings |
|---|---|---:|---:|---|
| Glimmer | High | 4m 14s | 19.61 GiB | Passed checks. The client could reuse expired credentials. |
| Qwen4 6-bit | Low | 4m 43s | 31.69 GiB | Passed checks, including the five-write limit. |
| Qwen4 8-bit | Low | 6m 44s | 41.72 GiB | Passed checks, using about 10 GiB more than 6-bit low. |
| Qwen4 6-bit | High | 15m 44s | 38.39 GiB | Passed checks. Took 11m 01s longer than 6-bit low. |
| Qwen4 8-bit | High | 5m 53s | 40.64 GiB | Reached 10 concurrent writes against a limit of five. |
| Ornith | Four repeats | 7m 10s–11m 32s | 75.45 GiB | All four reached the turn limit without completing Terraform. |

Glimmer low finished in 2m 28s but failed a mixed-batch test. Glimmer medium finished in 2m 19s and passed its own tests, yet wrote no tags when given a realistic EC2 event.

## Context size and earlier comparisons

Qwen4 6-bit low finished in 5m 38s at 64K, 4m 43s at 128K and 10m 14s at 256K. The largest request in the 256K trial fit within 128K. Two test timeouts cost 241 seconds, so the timings alone cannot isolate the effect of context size.

- [Qwen4 256K vs. 128K](256K-comparison.md) covers the concurrency checks and a packaging defect that left the expected Lambda bootstrap missing.

- [Glimmer, Ornith and Qwen4 at 128K](model-comparison.md) covers all 12 runs, verification logs and defects missed by generated tests. Ornith used the same prompt template at every requested reasoning level.
- [Qwen4 6-bit vs. 8-bit at 64K](8bit-comparison.md) documents the two 8-bit runs that stopped during context compression.
- [Qwen4 6-bit vs. 8-bit at 128K](128K-comparison.md) compares time, memory and generated code after both low-reasoning runs completed.
- [Qwen4 low vs. high reasoning at 128K](128K-high-comparison.md) explains how a batch of five messages targeting ten instances exposed the concurrency bug.

## How to read the results

The Splash runs used Hermes 1.1.1, Splash 1.9.2 and DFlash2 in text-only mode. [Elapsed time](metrics.py) excludes model loading and independent verification. Peak memory measures engine allocation only.

The repeated Splash trials used two batches with fixed ordering and shared caches. All runs used one task, so the ranking may change on other workloads. Verification used local checks and fake AWS clients. No infrastructure was deployed or tested against live AWS services.
