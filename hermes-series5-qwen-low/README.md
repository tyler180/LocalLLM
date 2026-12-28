# AWS Multi-Account Tag Compliance Pipeline

A working reference implementation of an event-driven tag compliance pipeline:

CloudTrail API events -> EventBridge rule -> SQS (with DLQ) -> Go Lambda
(AWS SDK v2) -> tag policy evaluation -> EC2/RDS tag writes via
allowlisted cross-account roles.

Everything here was built and verified **offline**: no AWS credentials were
read, no live AWS API was contacted, and nothing was deployed.

## What it does

- Consumes CloudTrail `RunInstances` (including multi-instance launches),
  `CreateVolume` (EBS) and `CreateDBInstance` (RDS) events delivered as
  EventBridge envelopes on an SQS queue.
- Resolves the **source account** (from `userIdentity.accountId`, cross-checked
  against the EventBridge `account` field) and **region** (`awsRegion`, falling
  back to the envelope region).
- Derives `createdby` from the caller identity, including assumed roles:
  an STS assumed-role ARN becomes `RoleName/session-name`; IAM users become
  `user/name`.
- Enforces `environment` from a configurable account -> dev/qa/prod mapping.
  Accounts with no mapping fail closed (permanent failure, DLQ after
  redrive) — the pipeline never guesses.
- Requires `managedby` and `createdby` (configurable list, validated to always
  include both). `managedby` falls back to a configured default when not
  requested at creation time.
- **Preserves existing valid tags**: matching tags are left untouched, and
  conflicting tags are reported in structured logs but never overwritten.
- **Skips Auto Scaling managed instances** (detected via the
  `aws:autoscaling:groupName` tag) — the ASG lifecycle owns those.
- **Dry-run by default** (`TAGPIPE_DRY_RUN=true`): planned writes are logged,
  nothing is sent to AWS.
- Bounds concurrency to **5** (in-process worker pool + Lambda reserved
  concurrency, hard-capped at 5 in both code and the Terraform module).
- Honours context cancellation: in-flight work finishes, remaining messages
  are marked retryable.
- Emits structured JSON logs (slog) with event id, resource kind/id, account,
  caller, dry-run flag and outcome.

## Layout

```
cmd/lambda/            Lambda entrypoint (SQS adapter; policy work delegated)
internal/events/       EventBridge/CloudTrail parsing + normalization
internal/policy/       tag policy evaluation (apply / conflict / preserve)
internal/pipeline/     orchestration: concurrency, dedupe, cancellation, outcomes
internal/awsclient/    TagWriter/RoleAssumer interfaces + AWS SDK v2 impls
internal/config/       env-var configuration with validation
internal/logging/      structured JSON logger
testdata/              realistic offline fixtures
modules/tag-compliance/  reusable Terraform module (queue, DLQ, rule, Lambda,
                         IAM, ESM, alarms)
examples/basic/        concrete example wiring
```

## Configuration (Lambda environment)

| Variable | Default | Meaning |
|---|---|---|
| `TAGPIPE_DRY_RUN` | `true` | log planned writes instead of applying |
| `TAGPIPE_MAX_CONCURRENCY` | `5` (hard cap 5) | worker pool size |
| `TAGPIPE_ACCOUNT_ENV` | — | JSON map `accountId -> dev\|qa\|prod` |
| `TAGPIPE_ROLE_ALLOWLIST` | — | JSON map `accountId -> {role_name, external_id?}` |
| `TAGPIPE_REQUIRED_TAGS` | `managedby,createdby` | required tag keys |
| `TAGPIPE_MANAGEDBY` | `tag-compliance` | default managedby value |
| `TAGPIPE_RETRY_ATTEMPTS` | `3` | in-function retry budget (documented below) |
| `TAGPIPE_LOG_LEVEL` | `info` | debug/info/warn/error |

## Retry semantics

- **Malformed messages** (bad JSON, missing eventID/region, CloudTrail
  `errorCode` events such as AccessDenied): classified `malformed`, reported as
  a batch item failure, and returned to the queue. The redrive policy moves
  them to the DLQ after `maxReceiveCount` (default 5) attempts. They are never
  retried in-function — reprocessing cannot fix a corrupt payload.
- **Throttling / timeouts** from EC2/RDS/STS (`Throttling*`,
  `RequestLimitExceeded`, `TooManyRequests`, timeouts): classified retryable.
  The in-function retry budget (`TAGPIPE_RETRY_ATTEMPTS`, exponential backoff
  capped at 20s via `awsclient.RetryBackoff`) applies before the message is
  returned to the queue.
- **Missing resources** (instance/volume/DB deleted between event and
  processing): permanent skip — tagging a deleted resource is pointless. The
  message is acked (not failed).
- **Unmapped accounts / missing role allowlist entries**: permanent failures;
  redrive will not fix configuration, so they land on the DLQ for review.
- **Duplicates**: an in-memory dedupe window (15 min TTL, mutex-guarded)
  suppresses repeat deliveries of the same CloudTrail `eventID` within a
  container. Across containers, `EnsureTags` is idempotent (identical
  key/value CreateTags is a no-op), so duplicate delivery is safe.
- **Partial batch failures**: the handler returns
  `SQSEventResponse.BatchItemFailures` (ESM configured with
  `ReportBatchItemFailures`), so only failed messages are redriven — successful
  ones are not reprocessed.

## Build, test, deploy (manual — not performed here)

```sh
make build        # GOOS=linux GOARCH=arm64 -> dist/bootstrap
make test         # go test -race ./...
make vet fmt-check
make tf-fmt tf-validate

# Deployment would be:
#   cd examples/basic && terraform init && terraform plan/apply
# (intentionally NOT done in this project)
```

The Terraform module packages `dist/bootstrap` via the `archive` provider
(`lambda_zip_path` variable) and deploys it as a `provided.al2023` arm64
function with handler `bootstrap`.

## Architecture notes

- EventBridge rule filters on `detail-type = "AWS API Call via CloudTrail"`
  plus the three event names; everything else never reaches the queue.
- The queue policy allows only `events.amazonaws.com` with an
  `aws:SourceArn` condition pinned to the rule.
- Lambda IAM is least-privilege: queue consume actions on the main queue only
  (no SendMessage — failures are reported via the response), `sts:AssumeRole`
  restricted to the exact allowlisted role ARNs, EC2/RDS tag actions, and
  scoped CloudWatch Logs.
- Alarms: DLQ not empty, queue age > 15 min, Lambda errors, Lambda throttles;
  optional SNS notification topic.
- Cross-account model: the pipeline runs in a management account, assumes
  `TagComplianceRole` (or configured name) in each member account, and tags
  resources there. Member accounts need a trust policy allowing the pipeline
  role.

## Limitations

- **Eventual consistency**: CloudTrail delivery can lag resource creation by
  seconds; tagging happens after the fact. Resources created untagged are
  briefly non-compliant. A periodic scan (out of scope) would close the gap.
- **Dedupe is per-container**: the in-memory window does not coordinate across
  Lambda containers; correctness then rests on idempotent tag writes.
- **No cross-account event aggregation configured**: this example assumes
  events arrive on the pipeline account's default bus (e.g. via Organization
  trail or a cross-account event bus). The module outputs the rendered event
  pattern for wiring a central bus.
- **Conflicts are report-only**: pre-existing non-compliant tag values are
  logged and counted but never overwritten, by design. Remediation is a manual
  (or separate, explicitly approved) process.
- ASG detection relies on the `aws:autoscaling:groupName` tag being present at
  processing time; very fast scale-out before the tag propagates could slip
  through one cycle.

## Operational recovery

1. **DLQ non-empty alarm fires**: inspect messages on the DLQ
   (`aws sqs receive-message` with the DLQ URL). Malformed payloads indicate
   producer/schema drift; `malformed` reason in the log line identifies the
   event id.
2. **Reprocess after a fix**: drain the DLQ back to the main queue with the
   standard `start-drain`/`drain-source-queue` pattern, or copy messages
   manually. Because tagging is idempotent and dedupe is best-effort,
   reprocessing already-compliant resources is a no-op.
3. **Unmapped account on DLQ**: add the account to `account_env` and the role
   allowlist, update the Lambda env (Terraform), then reprocess the DLQ.
4. **Throttle storms**: lower ESM `batch_size` or raise the visibility timeout;
   reserved concurrency (capped at 5) already bounds downstream call volume.
5. **Dry-run rollout**: deploy with `dry_run = true`, review
   `dry-run-plan` log lines for a representative window, then flip
   `TAGPIPE_DRY_RUN=false` per environment.

## Verification performed (offline)

- `gofmt -l .` clean, `go vet ./...` clean
- `go test -race ./...` — all packages pass, including concurrent duplicate
  delivery (20 goroutines, exactly one processed) and mixed success/failure
  batches with partial failure reporting
- `terraform fmt -recursive`, `terraform init -backend=false`,
  `terraform validate` for the module and the example