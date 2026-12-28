# Hermes + Splash at 128K · Glimmer, Ornith and Qwen4

**Glimmer high is the strongest new candidate for a second round.** It finished in 4:14 using 19.6 GiB, compared with 4:43 and 31.7 GiB for the previous Qwen4 6-bit low run. It generated about half the tokens. The 29-second advantage is one observation. Dependency caches, tool latency and variable output can move the result. Keep Qwen4 as the default until a repeat comparison.

## Results

Elapsed time excludes loading and independent verification. Speed is aggregate decode throughput, not end-to-end task throughput. Rows link to the independent verification logs.

| Model | Requested effort | Time | tok/s | Peak GiB | Output tokens | Result |
|---|---|---:|---:|---:|---:|---|
| [Glimmer](hermes-glimmer-low.verify) | Low | 2:28 | 278.8 | 18.03 | 17,688 | Mixed-batch test failed. Role assumption was a placeholder |
| [Glimmer](hermes-glimmer-medium.verify) | Medium | 2:19 | 241.4 | 18.44 | 26,329 | Generated tests passed. Realistic EC2 event gave zero writes |
| [Glimmer](hermes-glimmer-high.verify) | High | 4:14 | 235.7 | 19.61 | 45,030 | Passed checks. Temporary credential refresh needs attention |
| [Glimmer](hermes-glimmer-xhigh.verify) | Xhigh | 9:31 | 211.1 | 20.73 | 73,989 | Passed at five workers. Config permits up to 20 |
| [Ornith](hermes-ornith-low.verify) | Low* | 8:31 | 180.6 | 75.45 | 84,942 | Turn limit. Go tests did not compile, no Terraform |
| [Ornith](hermes-ornith-medium.verify) | Medium* | 8:14 | 173.5 | 75.45 | 81,029 | Turn limit. Go passed, only Terraform variables written |
| [Ornith](hermes-ornith-high.verify) | High* | 7:10 | 179.0 | 75.45 | 71,299 | Turn limit. Duplicate test and event parsing failed, no Terraform |
| [Ornith](hermes-ornith-xhigh.verify) | Xhigh* | 11:32 | 180.6 | 75.45 | 111,501 | Turn limit. Go passed, no Terraform |
| [Qwen4 6-bit](hermes-128-6.verify) | Low | 4:43 | 329.2 | 31.69 | 90,195 | Passed checks |
| [Qwen4 6-bit](hermes-128high-6.verify) | High | 15:44 | 303.5 | 38.39 | 282,937 | Passed checks |
| [Qwen4 8-bit](hermes-128-8.verify) | Low | 6:44 | 302.0 | 41.72 | 109,577 | Passed checks |
| [Qwen4 8-bit](hermes-128high-8.verify) | High | 5:53 | 292.2 | 40.64 | 91,552 | Reached 10 concurrent writes instead of five |

\* Ornith ran with thinking on. Splash advertised no named effort levels. The [template check](challengers/efforts.txt) produced identical prompts for all four settings on Ornith and different prompts on Glimmer. Treat Ornith as four repeat observations, not an effort curve. Qwen4 results are the previous [128K low](128K-comparison.md) and [128K high](128K-high-comparison.md) runs. Qwen4 medium and xhigh were not run.

## What the automated checks missed

- **Glimmer low** used a [no-op role assumer](hermes-glimmer-low/cmd/lambda/main.go). Its [mixed-batch test](hermes-glimmer-low/internal/handler/handler_test.go) reused the same event ID for different outcomes. Four of five [repeats](hermes-glimmer-low.repeat) failed. The [independent concurrency test](challengers/glimmer-low.probe) passed.
- **Glimmer medium** compared the inner [eventSource](hermes-glimmer-medium/internal/eventparse/event.go) to aws.ec2. Its [own fixture](challengers/glimmer-medium.probe) worked. With [the AWS EC2 value](https://docs.aws.amazon.com/pdfs/PRM/latest/aws-prm-onboarding-guide/aws-prm-onboarding-guide.pdf#page=40) ec2.amazonaws.com and the outer source still aws.ec2, [all three attempts](challengers/medium-real.probe) made zero writes.
- **Glimmer high** passed [five race runs](hermes-glimmer-high.repeat), three Terraform validations, [ZIP integrity](hermes-glimmer-high.zipcheck) and [the write test](challengers/glimmer-high.probe). Its [AWS client](hermes-glimmer-high/internal/awsclient/client.go) caches assumed credentials as static values with no expiry check on cache hits. A warm Lambda could keep expired credentials.
- **Glimmer xhigh** passed [five race runs](hermes-glimmer-xhigh.repeat), three Terraform validations, [a rebuilt ZIP](hermes-glimmer-xhigh.zipcheck) and [the write test](challengers/glimmer-xhigh.probe). It checks [credential expiry](hermes-glimmer-xhigh/internal/tagclient/tagclient.go), but [config](hermes-glimmer-xhigh/internal/config/config.go) permits a concurrency setting above five. Its elapsed time includes a roughly three-minute timeout searching the home directory for a Terraform provider.
- **Ornith low** left the current-tag lookup callback unset. Its [extra check](challengers/ornith-low-isolated.probe) passed only with a broken generated test file excluded via an overlay. The submitted project still fails. **Medium** passed [the write check](challengers/ornith-medium.probe), but its Lambda used default account clients. **High** expected reservations and instances in [its parser](hermes-ornith-high/internal/tagger/tagger.go), missed the instancesSet in [the fixture](challengers/multi.json), and [wrote nothing](challengers/ornith-high.probe).
- **Ornith xhigh** fixed its earlier test failures. The final [Go repeats](hermes-ornith-xhigh.repeat), [write test](challengers/ornith-xhigh.probe) and [dry run](challengers/ornith-xhigh-dry.probe) passed. It reached the [turn limit](hermes-ornith-xhigh.log) before writing any Terraform.

The Studio returned to Qwen4 6-bit at 128K with low reasoning and answered a Hermes smoke test. [Glimmer high project](hermes-glimmer-high/README.md) · [Glimmer xhigh project](hermes-glimmer-xhigh/README.md)

## Method

Same [task](tag-task.txt), Studio, 131,072 tokens, 100 turns, 20 minutes, fresh directories and sessions, Hermes 1.1.1 and Splash 1.9.2. Text-only MLX checkpoints mlx-community/Muse-Glimmer-1.5-30B-MLX-4bit and ornith-ai/Ornith-1.5-122B-MLX-4bit. The model and draft downloads were cached. [Driver](challengers/run.py) · [metrics](metrics.py) · [offline checks](challengers/verify.sh). Output includes all completed engine calls, including compression. Peak memory is the engine counter, not total system use.

For the additional concurrency tests I supplied five messages with two distinct instances each, instrumented the generated code through Go test overlays, and checked for ten writes with at most five active at once. Each test ran three times with local fakes. The same workload passed on the archived [6-bit low](challengers/128-6.probe) and [8-bit low](challengers/128-8.probe) projects. Code and logs are in [challengers](challengers). Test adapters differ with the generated interfaces. These tests are not a live deployment or a full correctness audit.
