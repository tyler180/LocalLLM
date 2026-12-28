# Qwen4 6-bit with low reasoning · 256K vs 128K

**Keep 128K for this task.** The Studio now serves 131,072 tokens on localhost port 18192. The Hermes splash profile matches it, and a live response confirmed low reasoning. The 256K run used a separate temporary endpoint and profile.

| Context | Time | Decode tok/s | Peak GiB | Generated tokens | Requests |
|---|---:|---:|---:|---:|---:|
| 64K | 5:38 | 318.1 | 33.47 | 86,396 | 64 |
| 128K | 4:43 | 329.2 | 31.69 | 90,195 | 41 |
| 256K | 10:14 | 346.7 | 31.96 | 95,730 | 69 |

The 256K run's largest input was 127,405 tokens. Even the largest combined input and output was 128,293, within 128K. A larger window can still change when Hermes compresses history. This was one run per setting. Two Go test timeouts consumed 241 seconds before Hermes corrected the problem. Dependency setup took another 34 seconds. The measured time difference cannot be attributed to context size alone.

## 256K checks

- [Generated project](hermes-256-6/tag-compliance-pipeline/README.md) · 34 Go test functions. [Independent checks](hermes-256-6.verify) passed formatting, vet, race tests and Terraform initialization and validation for the module and example. [Five race repetitions](hermes-256-6.repeat) passed.
- [Additional Go test](limit256_test.go) · Five messages, each containing two distinct instances. [All three runs](limit256.log) recorded five simultaneous writes and ten total using fake clients. The overlay left the generated project unchanged.
- **Packaging defect** · The [example](hermes-256-6/tag-compliance-pipeline/terraform/environments/example/main.tf) passes dist/tag-processor.zip to the [module](hermes-256-6/tag-compliance-pipeline/terraform/modules/tag-pipeline/main.tf), which archives it again. The original ZIP passed its integrity check but contained only tag-processor. The configured handler is bootstrap. No deployment or live AWS integration test was performed. The benchmark output is preserved as generated.

Same [prompt](tag-task.txt), Studio, Hermes 1.1.1, Splash 1.9.2, Qwen4-35B-A3B-6bit-text, low effort, 100 turns and 20-minute limit as the [128K trial](128K-comparison.md). [Metrics](metrics.py) use completed engine requests and engine peak memory. Wall time excludes startup and independent verification.
