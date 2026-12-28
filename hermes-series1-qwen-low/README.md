# AWS Multi-Account Tag Compliance Pipeline

A working reference implementation of an infrastructure-engineering
pipeline that enforces mandated tags (`environment`, `managedby`,
`createdby`) on EC2 and RDS resources the moment they are created.

Everything here was built and tested **locally and offline**: no AWS
credentials were read, no live AWS APIs were contacted, and nothing was
deployed. Unit tests run against fakes; Terraform is validated with
`terraform init -backend=false` + `terraform validate` only.

## Architecture

```
CloudTrail management events (all accounts in the org)
        |
        v
EventBridge default event bus
  rule: source in [aws.ec2, aws.rds]
        detail-type = "AWS API Call via CloudTrail"
        detail.eventName in [RunInstances, CreateVolume, CreateDBInstance]
        |
        v  (queue policy: only this rule may SendMessage)
SQS main queue  ---- redrive (maxReceiveCount=4) ---->  SQS DLQ
        |
        v  (event source mapping, batch=10, ReportBatchItemFailures)
Lambda (Go, AWS SDK v2, provided.al2023)
  1. Parse EventBridge/CloudTrail JSON           (internal/event)
  2. Resolve account, region, caller             (internal/event)
  3. Resolve environment from account->env map  (internal/policy)
  4. Derive createdby from caller (assumed-role-safe)
  5. Read existing tags; plan add/preserve/conflict/skip
  6. Apply missing tags via EC2 CreateTags / RDS AddTagsToResource
     (home account: execution role; member accounts: allowlisted
      TagComplianceRole assumed via STS)
```

Go packages:

- `internal/event` — SDK-free parsing of EventBridge-wrapped or raw
  CloudTrail events; caller normalization; resource-id extraction for
  `RunInstances` (multi-instance), `CreateVolume`, `CreateDBInstance`.
- `internal/policy` — config from environment variables, account->env
  mapping, cross-account role allowlist, desired-tag derivation,
  plan (preserve/conflict/skip), error classification for redrive.
- `internal/clients` — AWS SDK v2 implementations (EC2, RDS, STS) behind
  interfaces; per account+region client cache; STS assumption restricted
  to the allowlist.
- `internal/pipeline` — batch processing: bounded concurrency (default 5,
  semaphore), singleflight dedup of concurrent duplicate deliveries,
  cancellation handling, structured `log/slog` JSON logging, partial batch
  failure reporting, and the `aws-lambda-go` entrypoint.
- `cmd/tag-compliance` — Lambda wiring; fails fast (exit 1) on bad config.

## Behavior rules

- **Mandated tags.** Every governed resource must end up with
  `environment` (from the `ACCOUNT_ENV_MAP` account mapping), `createdby`
  (derived from the caller: `user/<name>`, `assumed-role/<Role>` with the
  session dropped so it is stable across re-assumption, or
  `principal/<name>` fallback), and `managedby` (request-supplied tag wins,
  else `MANAGED_BY_DEFAULT`). Unmapped account or unresolvable `managedby`
  is a permanent failure; an unattributable caller (AWS service principal)
  is skipped with a warning.
- **Preserve, never overwrite.** Existing tags are read first. Missing
  mandated tags are added; existing tags with a *different* value are
  reported as conflicts at ERROR level and preserved. Non-mandated tags
  (including creator-requested tags, which EC2/RDS already applied at
  creation time) are never touched.
- **Auto Scaling skip.** Instances carrying `aws:autoscaling:groupName`
  are never tagged; the ASG's own tag policy stays authoritative. Skipped
  instances are excluded from batched tagging calls.
- **Dry-run by default.** `DRY_RUN` unset or invalid => dry-run ON. The
  pipeline logs intended actions and makes no tagging API calls. Set
  `DRY_RUN=false` to enforce.
- **Concurrency bound.** `MAX_CONCURRENCY` (default 5) bounds in-flight
  events per invocation; Terraform also pins Lambda reserved concurrency
  to 5 so total in-flight work stays bounded.
- **Batching.** Resources with identical tag plans are merged into one
  `CreateTags` / `AddTagsToResource` call (e.g. a 2-instance RunInstances
  is one API call).

## Retry semantics (documented, implemented)

SQS is at-least-once. The Lambda uses `ReportBatchItemFailures`: only
failed items are returned as `batchItemFailures`; everything else is acked.

| Situation | Classification | SQS outcome |
|---|---|---|
| Success, intentional skip (ASG, compliant, no resources, unattributable caller) | ok | acked |
| Resource already deleted (`*.NotFound`) | gone | acked + warning log (retry is futile) |
| Throttling / 5xx / `InternalError` / `SlowDown` / context cancellation | transient | reported as batch failure -> redelivered after visibility timeout; lands on DLQ after `max_receive_count` (default 4) |
| Malformed JSON/event, unmapped account, missing `managedby` | permanent | reported as batch failure; redrive will not help, but the message still exhausts receive count and lands on the DLQ for triage |

Idempotency: `CreateTags`/`AddTagsToResource` upsert, so redelivery is
safe. Additionally, a per-`eventID` singleflight inside the Lambda
collapses concurrent duplicate deliveries (tested with 12 concurrent
duplicate messages -> exactly one tagging call), and cached outcomes make
redeliveries within the same execution environment free.

Backoff note: SQS redelivery uses the visibility timeout, not exponential
backoff. With `max_receive_count=4` and a 300s visibility timeout, a
persistently throttled message is retried over ~20 minutes before DLQ.
If you need faster triage, lower the DLQ threshold alarm instead of the
visibility timeout.

## Building, testing, deploying

Local checks (all offline):

```sh
make test        # go test -race ./...
make fmt vet     # gofmt + go vet ./...
make package     # builds build/bootstrap (linux/arm64) -> build/tag-compliance.zip
make tf-fmt      # terraform fmt -recursive
make tf-validate # terraform init -backend=false + validate (example config)
```

Deployment (operator action, requires real AWS credentials — deliberately
not performed by this repo):

1. `make package` (adjust `GOARCH=x86_64` if not arm64).
2. In each member account, deploy `TagComplianceRole` (trust policy: the
   home account; permissions: `ec2:CreateTags`, `ec2:DescribeInstances`,
   `ec2:DescribeVolumes`, `rds:AddTagsToResource`, `rds:ListTagsForResource`).
3. In the home account: `cd terraform/examples/basic`, set real account IDs
   in `account_env_map` and `role_allowlist`, then
   `terraform init && terraform plan && terraform apply`.
4. Watch the dry-run logs, confirm intended actions, then set
   `dry_run = false` and apply again.

## Operational recovery

- **DLQ triage.** Alarm `tag-compliance-dlq-not-empty` fires on any visible
  DLQ message. Inspect messages (they carry the original CloudTrail event);
  common causes: unmapped account (fix `account_env_map`), role not in
  allowlist (fix `role_allowlist` + member trust), malformed events.
- **Redrive.** After fixing the cause, redrive the DLQ back to the main
  queue (e.g. `aws sqs start-message-move-task` with a JSON source ARN, or
  a small script). Tagging is idempotent, so blind redrive is safe.
- **Stuck consumer.** `tag-compliance-queue-age` / `esm-iterator-age`
  alarms indicate the Lambda is failing or throttled; check
  `tag-compliance-lambda-errors` / `-throttles`.
- **Wrong tags applied.** Conflicts are logged at ERROR with
  `key/existing/desired`; because existing tags are never overwritten,
  remediation is a manual `CreateTags`/`AddTagsToResource` after agreeing
  on the correct value.
- **Rollback.** Set `DRY_RUN=true` (or `dry_run = true` in Terraform) —
  the pipeline goes read-only immediately; no code rollback needed.

## Limitations

- Governs only `RunInstances`, `CreateVolume`, `CreateDBInstance`. Other
  creation APIs (LaunchTemplate-based launches still surface as
  RunInstances; but e.g. `CreateDBCluster`, `RunTask`, ASG activities) are
  out of scope by design — extend `event.extractResources` and the rule's
  `event_names`.
- Enforcement is *after the fact* (seconds of latency via EventBridge/SQS);
  it is not a prevention control. For prevention use SCPs or
  `aws:RequestTag` conditions.
- Conflicts are reported, not resolved: a pre-existing wrong value stays
  wrong until a human fixes it (by design — never overwrite).
- EC2 tagging actions do not support resource-level IAM permissions, so
  the EC2 statement uses `Resource "*"`; scoping comes from the EventBridge
  filter and the account/env mapping. RDS is resource-scoped.
- The singleflight dedup cache is per-Lambda-container and bounded by
  container lifetime; cross-container duplicates rely on idempotent tagging
  (correct, but can cause a redundant API call).
- No cross-region dispatch: the Lambda processes events in whatever region
  the event names, creating clients per region on demand.
- Terraform example uses account IDs as placeholders; real IDs required.

## Layout

```
cmd/tag-compliance/        Lambda entrypoint
internal/event/            CloudTrail/EventBridge parsing (+tests)
internal/policy/           config, env mapping, allowlist, plans, retry classes (+tests)
internal/clients/          AWS SDK v2 EC2/RDS/STS behind interfaces
internal/pipeline/         batch processing, dedup, concurrency (+tests w/ fakes)
fixtures/                  realistic event samples incl. malformed
terraform/modules/tag-compliance-pipeline/   reusable module
terraform/examples/basic/                    concrete example
Makefile                   build/package/test/tf targets
```
