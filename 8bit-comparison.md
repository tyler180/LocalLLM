# Qwen4 35B A3B on Hermes and Splash

Keep 6-bit for this workflow. Both 8-bit sessions stopped with the same Hermes error, “Context compression is already running for this session.” Neither delivered tests or Terraform. This compares end-to-end performance on one prompt. It cannot establish whether quantization caused the error or which model is more accurate in general.

| Run | Elapsed | Decode tok/s | Peak GiB | Output tokens | Completed requests | Offline results |
|---|---:|---:|---:|---:|---:|---|
| [6-bit](hermes-low.verify) | 5:38 | 318.1 | 33.47 | 86,396 | 64 | Go vet, repeated race tests, formatting and three Terraform validations passed |
| [8-bit](hermes-eight.verify) | 3:09 | 263.2 | 37.48 | 47,290 | 12 | Stopped early. Two SQS SDK compilation errors |
| [8-bit retry](hermes-eight2.verify) | 6:04 | 276.0 | 39.94 | 95,689 | 38 | Go vet passed. No test files, fixtures or Terraform. All seven Go files needed formatting |

The first 8-bit implementation [read current tags](hermes-eight/internal/tagger/tagger.go) before applying policy, improving on the 6-bit version’s reliance on creation-time tags. The project still failed to compile. The retry’s race command returned success because there were no tests. Neither attempt was manually repaired.

## Method and limits

The [prompt](tag-task.txt) was identical. Both 8-bit runs started in fresh directories with new Hermes sessions. The baseline is the saved 6-bit low-reasoning trial. Same Studio, Hermes 1.1.1, Splash 1.9.2, DFlash2, low effort, 65,536-token context, 100 turns and nine-minute ceiling. The 8-bit model was mlx-community/Qwen4-35B-A3B-8bit in language-only mode. The baseline was mlx-community/Qwen4-35B-A3B-6bit-text. No live AWS testing.

[Metrics](metrics.py) use completed Splash requests, including auxiliary work, and engine peak memory. Wall time excludes loading and independent checks. Both 8-bit clients exited with errors before the runner shut down their servers, interrupting a remaining background compression request each time. The 6-bit service was restored and its model ID verified.
