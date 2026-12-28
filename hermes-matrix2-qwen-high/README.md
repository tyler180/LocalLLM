# AWS Multi-Account Tag Compliance Pipeline

An infrastructure-engineering benchmark: CloudTrail management events flow
through EventBridge into SQS, and a Go Lambda (AWS SDK Go v2) enforces a tag
policy on newly created EC2 instances, EBS volumes and RDS DB instances across
multiple AWS accounts. All supporting infrastructure is defined in reusable
Terraform modules with a concrete example.

Everything in this repository builds, tests and validates **fully offline**.
No AWS credentials are read, no live AWS APIs are contacted, and nothing is
deployed by the checks below.

## Architecture

```
 member accounts (dev/qa/prod)                hub account
 ┌────────────────────────────┐        ┌──────────────────────────────────────┐
 │ CloudTrail (mgmt events)   │        │  EventBridge bus: tag-compliance-bus │
 │   local rule matches       │──Put──▶│   rule: aws.ec2  RunInstances,       │
 │   RunInstances/CreateVolume│Events  │          CreateVolume                │
 │   CreateDBInstance         │        │   rule: aws.rds  CreateDBInstance    │
 └────────────────────────────┘        │        │ input transformer: $.detail │
                                       │        ▼                             │
                                       │   SQS main queue ──(maxReceive=5)──▶ DLQ
                                       │        │ event source mapping        │
                                       │        │ ReportBatchItemFailures      │
                                       │        ▼                             │
                                       │   Lambda (Go, SDK v2, provided.al2023)
                                       │    1. parse + classify event         │
                                       │    2. resolve account/region/env     │
                                       │    3. derive createdby from caller   │
                                       │    4. describe resource + merge plan │
                                       │    5. (dry-run log | CreateTags)     │
                                       │        │ assume allowlisted role     │
                                       └────────┼─────────────────────────────┘
                                               ▼
                                     member account resources get tagged
```

Flow, step by step:

1. CloudTrail records management events in each member account. A local rule
   (or the hub's CloudTrail-to-EventBridge integration) forwards matching
   events onto the central bus via `events:PutEvents`; the bus policy
   allowlists exactly the configured member account IDs.
2. Bus rules match only the three create APIs of interest
   (`RunInstances`, `CreateVolume`, `CreateDBInstance`) and deliver to SQS
   through an input transformer that strips the EventBridge envelope down to
   the CloudTrail event body. Filtering happens at the bus, not in the Lambda.
3. An SQS event source mapping (batch size 10, `ReportBatchItemFailures`)
   invokes the Lambda. Only messages reported as failures are redelivered.
4. The Lambda processes each message with at most `MAX_INFLIGHT` (default 5)
   concurrent workers, honours context cancellation, and enforces:
   - `environment` — from the configurable account→env mapping (dev/qa/prod
     only, validated in Terraform); unmapped accounts are skipped.
   - `createdby` — derived from the CloudTrail caller identity, never guessed:
     assumed roles become `assumed-role/<Role>/<Session>`, IAM users become
     `iam-user/<name>`, root becomes `root`. Unsupported identity types
     (AWSService, Federated, malformed ARNs) fail the message with a clear
     log instead of inventing an owner.
   - `managedby` — required; applied from `MANAGEDBY_DEFAULT` when configured,
     otherwise reported as a `compliance_violation` and left unset.
5. Before writing, the Lambda describes each resource, **preserves existing
   valid tags**, reports `tag_conflict` (existing value differs) without
   overwriting, skips Auto Scaling managed instances
   (`aws:autoscaling:groupName`), and skips events whose API call already
   failed (`errorCode` present) or that target unsupported APIs.
6. `DRY_RUN` defaults to `true`: plans are logged as `dry_run_plan` and no
   write APIs are called. Flipping it to `false` is a deliberate act.
7. Cross-account: same-account targets use the Lambda's own credentials;
   foreign accounts go through STS with only the allowlisted role names
   (`ALLOWED_ROLE_NAMES` + `ROLE_ARN_TEMPLATE`). Each member account hosts a
   role of that name trusting the hub account with `ec2:CreateTags` /
   `rds:AddTagsToResource`.

## Repository layout

```
cmd/tag-compliance/          Lambda entrypoint (env config, slog JSON, lambda.Start)
internal/pipeline/           core logic, 100% offline-testable
  config.go                  env-driven configuration + validation
  events.go                  EventBridge/CloudTrail parsing (envelope or bare detail)
  classify.go                event → resource kind + IDs (multi-instance aware)
  caller.go                  createdby derivation from userIdentity
  tagger.go                  interfaces, merge/conflict policy, ASG detection
  retry.go                   throttle detection + exponential backoff
  dedupe.go                  TTL cache + singleflight duplicate suppression
  handler.go                 SQS batch processing, partial batch failures
  testdata/                  realistic CloudTrail event fixtures
internal/awsclients/         SDK v2 adapters (EC2, RDS, STS assume-role factory)
terraform/modules/tag-compliance/   reusable module (bus, rules, SQS+DLQ, Lambda,
                                    IAM, ESM, alarms)
terraform/examples/basic/    concrete example wiring three member accounts
Makefile                     build / package / check / terraform targets
```

## Build, test, package

```sh
make check        # gofmt -l, go vet ./..., go test -race ./...
make package      # builds build/bootstrap.zip (linux/arm64 Lambda artifact)
make tf-fmt       # terraform fmt -recursive
make tf-validate  # terraform init -backend=false + validate (module and example)
```

Tests are fully offline: AWS-facing behavior lives behind the `EC2Tagger`,
`RDSTagger` and `ClientFactory` interfaces, and the suite exercises them with
fakes — including concurrent duplicate delivery (four parallel deliveries of
one message id tag exactly once), mixed batches where one malformed message
fails while healthy messages in the same batch succeed, throttle retry
exhaustion, cancellation, and bounded concurrency.

## Deployment (manual, never run by these checks)

1. `make package` → produces `build/bootstrap.zip`.
2. In each member account, create the allowlisted role
   (`tag-compliance-access` by default) with a trust policy for the hub
   account and permissions for `ec2:CreateTags`, `rds:AddTagsToResource`,
   plus the describe actions.
3. `cd terraform/examples/basic && terraform init && terraform plan` —
   review, then `terraform apply`. Dry-run is on by default.
4. Review `dry_run_plan` log lines in CloudWatch, then set `dry_run = false`
   and re-apply to start writing tags.

## Retry semantics

- **In-invocation:** throttling errors (`Throttling*`, `RequestLimitExceeded`,
  `SlowDown`, HTTP 429-style codes) are retried up to `MAX_RETRIES` (default
  3) times with exponential backoff (100ms base, 5s cap), respecting context
  cancellation. Non-throttle errors fail fast.
- **Across deliveries:** the event source mapping uses partial batch failure
  reporting (`ReportBatchItemFailures`). Only messages whose processing
  actually failed (malformed JSON, describe/write failures after retries,
  invalid identities) are returned as `batchItemFailures` and redelivered by
  SQS. Skips (unsupported events, API-error events, unmapped accounts,
  missing resources, ASG-managed instances) succeed and are never redelivered.
- **Redrive:** after `maxReceiveCount` (default 5) failed deliveries the
  message moves to the DLQ.
- **Duplicates:** SQS is at-least-once. A TTL-bounded (10 min) completed cache
  plus an in-flight singleflight map suppress duplicate processing of the same
  message id, even under concurrent delivery. Failures are deliberately *not*
  cached so redelivery keeps working. Tagging is also idempotent by policy
  (compliant tags are never re-applied).

## Operational recovery

- **DLQ investigation:** the `dlq-not-empty` alarm fires when anything lands
  in the DLQ. Read the message body (it is the CloudTrail event), find the
  matching structured log line by `msg_id`/`event_id`, fix the cause
  (permission, missing mapping, malformed producer), then redrive:
  `aws sqs start-message-move-task --source-arn <dlq-arn> --destination-arn <queue-arn>`
  (or move messages individually with `receive-message` + `change-message-visibility`).
- **Backlog:** `queue-backlog-age` fires when the oldest message exceeds 15
  minutes — usually means the Lambda is throttled, disabled, or misconfigured.
  Check `lambda-errors` / `lambda-throttles` alarms and the ESM state.
- **Conflict cleanup:** `tag_conflict` logs name the resource, tag key,
  existing and desired values. The pipeline intentionally never overwrites;
  reconcile manually.
- **Violations:** `compliance_violation` logs mark resources that lack a
  required tag with no configurable default (`managedby`). Decide a default
  (`MANAGEDBY_DEFAULT`) or fix upstream.
- **Rollback:** flipping `dry_run = true` stops all writes immediately; the
  queue keeps buffering events so nothing is lost while paused.

## Configuration (Lambda environment)

| Variable             | Default                              | Purpose                                    |
|----------------------|--------------------------------------|--------------------------------------------|
| `ENV_ACCOUNT_MAP`    | — (required)                         | JSON account→environment map (dev/qa/prod) |
| `REQUIRED_TAGS`      | `managedby,createdby`                | enforced tag keys (environment is always enforced) |
| `MANAGEDBY_DEFAULT`  | empty                                | value for missing `managedby`; empty = report only |
| `DRY_RUN`            | `true`                               | log plans instead of writing tags          |
| `ALLOWED_ROLE_NAMES` | empty                                | cross-account roles the Lambda may assume  |
| `ROLE_ARN_TEMPLATE`  | `arn:aws:iam::{account}:role/{role}` | role ARN template                          |
| `SELF_ACCOUNT_ID`    | resolved via STS                     | hub account id (skips AssumeRole for self)|
| `MAX_INFLIGHT`       | `5`                                  | concurrent resources per invocation        |
| `MAX_RETRIES`        | `3`                                  | throttle retry budget                      |

Invalid configuration fails fast at cold start (`os.Exit(1)`) rather than
running with a weaker policy.

## Limitations

- **Single-invocation dedupe.** The duplicate cache is in-process. Two
  concurrent Lambda invocations receiving the same message id (possible only
  if SQS redelivers after visibility timeout while the first invocation is
  still running) could tag twice; tagging is idempotent, so the outcome is
  still correct, just with a redundant API call.
- **Account resolution.** The target account is the event's
  `userIdentity.accountId` and the region is `awsRegion`. Cross-account
  *resource ownership* (e.g. a delegated-admin account creating resources in
  member accounts) is not inferred; such events must arrive from the account
  that owns the resource, or the pipeline will look in the wrong account and
  report the resource missing.
- **No overwrite policy.** Conflicting existing tags are reported, never
  changed. There is no remediation/reconciliation loop — that is deliberately
  out of scope.
- **Create APIs only.** Delete/modify events are ignored by the bus rules;
  tags on pre-existing resources are not backfilled.
- **RDS describe is per-identifier.** The RDS API accepts one identifier per
  call, so multi-instance batches cost more describe calls (EC2 batches by
  50).
- **ASG skip is tag-based.** Instances are skipped when they carry
  `aws:autoscaling:groupName`; instances launched by ASG before that tag is
  applied could be tagged (harmless) — the reverse (tagging removed later) is
  the ASG's job.
- **No KMS/encryption extras.** Queues use SQS-managed SSE; no CMK wiring.
- **Alarms are basic.** Depth/age/error/throttle alarms only; no
  percentile-based or composite alarms.

## Checks performed (this repo, offline)

```
gofmt -l .                  → clean
go vet ./...                → clean
go test -race ./...         → all packages pass
terraform fmt -recursive    → clean
terraform init -backend=false + validate
  (module and example)      → "Success! The configuration is valid."
make package                → build/bootstrap.zip produced
```