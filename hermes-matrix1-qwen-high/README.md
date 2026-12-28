# AWS Multi-Account Tag Compliance Pipeline

A working infrastructure-engineering benchmark: CloudTrail API events are
routed through EventBridge to SQS, where a Go Lambda (AWS SDK v2) evaluates
and enforces tag compliance on newly created resources across accounts.

Everything here is built and tested **locally and offline**. No AWS
credentials are read, no live AWS APIs are contacted, and no deployment is
performed by the test suite.

## Architecture

```
Member accounts (CloudTrail -> default event bus)
        |
        v
EventBridge rule (filter: RunInstances / CreateVolume / CreateDBInstance)
        |
        v
SQS main queue (long polling, redrive policy)
        |                        \-- on exhaustion (maxReceiveCount) --> DLQ
        v
Lambda event source mapping (ReportBatchItemFailures, batch_size=10)
        |
        v
Go Lambda (AWS SDK v2)
  - parse CloudTrail event (single, {"detail":...}, or {"Entries":[...]})
  - derive source account + region from the event
  - resolve caller identity (assumed-role session ARNs normalized to role ARN)
  - enforce policy: environment (account map), managedby, createdby
  - skip Auto Scaling managed instances (aws:autoscaling:groupName)
  - dry-run by default; writes only when TAG_DRY_RUN=false
  - bounded concurrency (5 workers per batch, reserved Lambda concurrency 5)
  - partial batch failure reporting -> only failed messages are retried
```

### Components

| Path | Purpose |
|---|---|
| `cmd/tag-pipeline-lambda` | Lambda entrypoint; wires SDK v2 EC2/RDS clients |
| `internal/events` | CloudTrail event parsing, caller resolution, target extraction |
| `internal/tags` | Policy engine: required tags, conflicts, allowlists, env mapping |
| `internal/remediate` | Tag writes via SDK v2 (`CreateTags`, `AddTagsToResource`) behind narrow interfaces |
| `internal/orchestrator` | Batch pipeline: concurrency bound, cancellation, dedup, partial failures |
| `internal/config` | Env-var configuration loading with safe defaults |
| `terraform/modules/tag-compliance` | Reusable module: queues, DLQ, rule, Lambda, IAM, ESM, alarms |
| `terraform/examples/basic` | Concrete example wiring with a 3-account dev/qa/prod mapping |
| `testdata/` | Realistic CloudTrail event fixtures used by tests |

## Tag policy

Required tags on every created resource:

- `environment` — derived from the source account via a configurable
  account-to-environment map. Unmapped accounts produce a violation, never a
  guess (unless a default environment is configured).
- `managedby` — caller-supplied value wins; otherwise the configured
  `TAG_MANAGED_BY_DEFAULT`. Missing with no default is a violation.
- `createdby` — derived from the caller identity. Assumed-role session ARNs
  (`arn:aws:sts::…:assumed-role/Role/session`) are normalized to the stable
  role ARN (`arn:aws:iam::…:role/Role`). Cross-account roles must be in the
  allowlist (`TAG_ALLOWED_ROLE_ARNS`) or the event is rejected.

Existing valid tags are **preserved**. When an existing tag disagrees with
policy, the pipeline logs a `conflict` finding and does not overwrite it.

Auto Scaling managed instances (events carrying
`aws:autoscaling:groupName`) are skipped by default.

## Configuration (environment variables)

| Variable | Default | Meaning |
|---|---|---|
| `TAG_DRY_RUN` | `true` | Evaluate and log only; never write tags |
| `TAG_ENVIRONMENT_ACCOUNT_MAP` | `{}` | JSON map of account ID -> environment |
| `TAG_ALLOWED_ROLE_ARNS` | (empty = allow all) | Comma-separated trusted role ARNs |
| `TAG_MANAGED_BY_DEFAULT` | (empty) | Fallback value for `managedby` |
| `TAG_DEFAULT_ENVIRONMENT` | (empty) | Fallback environment for unmapped accounts |
| `TAG_SKIP_ASG_MANAGED` | `true` | Skip ASG-managed instances |
| `LOG_LEVEL` | `info` | `debug`/`info`/`warn`/`error` |

## Retry semantics

SQS is at-least-once; the pipeline is designed around that:

1. **Duplicate deliveries** are collapsed by an in-memory eventID claim table
   (per Lambda instance). The first concurrent claimer processes; others skip.
   For stronger cross-instance idempotency, back `claimEvent` with a DynamoDB
   idempotency table keyed on eventID (see Limitations).
2. **Transient failures** (EC2/RDS throttling, 5xx, network) release the
   eventID claim and are reported as batch item failures. SQS redelivers only
   those messages after the visibility timeout expires; the SDK's own retries
   handle short throttling bursts inside a single invocation.
3. **Deterministic failures** are acknowledged (not retried), because retrying
   cannot succeed:
   - malformed / unparseable messages (logged at error level for alarms)
   - event extraction failures (missing instance IDs, etc.)
   - policy rejections (role not allowlisted)
   - missing resources (`ErrResourceNotFound`, e.g. rapid scale-in)
4. **Exhausted retries**: after `maxReceiveCount` (default 5) receives, the
   message moves to the DLQ (14-day retention) and the `dlq-messages` alarm
   fires. Redrive from the DLQ after fixing the root cause.
5. **Cancellation**: on context cancellation (Lambda shutdown, batch timeout)
   remaining messages are marked retryable so they are redelivered rather than
   dropped.

Concurrency is bounded twice: 5 in-process workers per batch, and reserved
Lambda concurrency of 5 across invocations (Terraform variable
`reserved_concurrency`).

## Build, test, package

```sh
make all        # gofmt, go vet, go test, package
make race       # go test -race ./...
make package    # cross-compile linux/arm64 + zip -> build/tag-pipeline-lambda.zip
```

Or directly:

```sh
gofmt -l .
go vet ./...
go test -race ./...
```

Tests run fully offline against fixtures in `testdata/` and in-memory fakes of
the EC2/RDS SDK interfaces. They cover: multi-instance RunInstances, EBS
CreateVolume, RDS CreateDBInstance, assumed-role caller derivation, ASG skip,
concurrent duplicate delivery (race-tested), mixed successful/failed batches
with partial failure attribution, malformed messages, missing resources,
throttling propagation, concurrency bound, and cancellation.

## Deployment (instructions only — not executed here)

1. `make package`
2. `cd terraform/examples/basic && terraform init && terraform plan`
3. Review the plan; the module deploys dry-run by default.
4. `terraform apply`
5. Watch CloudWatch Logs for `violation`/`conflict` findings; when satisfied,
   set `dry_run = false` and apply again.

The module creates: SQS main queue + DLQ with redrive policy, EventBridge rule
with event filtering, Lambda + least-privilege IAM role, event source mapping
with `ReportBatchItemFailures`, reserved concurrency, and CloudWatch alarms
(DLQ depth, queue age, Lambda errors, Lambda throttles) with optional SNS/email.

## Operational recovery

- **DLQ non-empty**: alarm fired. Inspect messages (`aws sqs receive-message`
  on the DLQ), classify (poison vs transient), fix, then redrive.
- **Wrong tags applied**: flip `dry_run = true`, redeploy, investigate findings
  in logs; conflicts are never auto-overwritten, so remediation is bounded.
- **Throttling storms**: queue age alarm fires; raise `reserved_concurrency`
  or request EC2/RDS quota increases. Messages wait safely on the queue.
- **Poison message**: malformed messages are acked by design to protect the
  queue; error-level logs are the detection channel. Wire a log-metric alarm
  on `level=ERROR` if stricter handling is required.

## Limitations

- Dedup is per-Lambda-instance in-memory. Across instances, a duplicate
  delivery within the visibility window could double-process; tag writes are
  idempotent in AWS, so the impact is duplicate log noise, not corruption. A
  DynamoDB-backed claim table removes this entirely.
- `ec2:CreateTags` cannot be resource-scoped across arbitrary accounts, so the
  IAM policy scopes by action with an `aws:RequestTag/environment` condition
  instead. RDS `AddTagsToResource` is scoped to `*` similarly.
- The pipeline tags resources after creation (async). Resources briefly exist
  untagged; for pre-creation enforcement use SCPs/tag policies instead.
- Only the three covered CloudTrail actions are handled; other create events
  are silently acked. Extending means adding an extractor and an EventBridge
  pattern entry.
- Cross-account ingestion assumes member accounts publish CloudTrail to a
  shared event bus (or per-account rules target this queue with bus policies);
  wiring that is account-topology specific and left to the operator.
- Terraform state/backend is intentionally local (`terraform init
  -backend=false` validates without one); production use should configure a
  remote backend.

## Checks performed (this environment)

- `gofmt -l .` — clean
- `go vet ./...` — clean
- `go test -race ./...` — all packages pass
- `terraform fmt -recursive` — clean
- `terraform init -backend=false` + `terraform validate` — see run log
- `make package` — produces `build/tag-pipeline-lambda.zip` (linux/arm64)