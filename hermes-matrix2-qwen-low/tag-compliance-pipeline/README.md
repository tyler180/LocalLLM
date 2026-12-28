# AWS Multi-Account Tag Compliance Pipeline

An infrastructure engineering benchmark: enforce required tags
(`environment`, `createdby`, `managedby`) on AWS resources created via
CloudTrail, across multiple accounts, without ever touching resources that
already carry valid tags.

Built and tested **fully offline**: no AWS credentials are read, no live AWS
API is contacted, and nothing is deployed. All AWS interactions in tests go
through in-memory fakes behind small Go interfaces.

## Architecture

```
CloudTrail mgmt events (RunInstances, CreateVolume, CreateDBInstance)
        |
        v
EventBridge rule (filtered: source=aws.cloudtrail, eventName in [...])
        |  retry policy: 3 attempts / 1h max age
        v
SQS work queue  <---- redrive ----  SQS DLQ (14d retention)
        |  long polling, batch 10, visibility 300s
        v
Go Lambda (AWS SDK v2, provided.al2023, arm64)
  - parses CloudTrail detail (single + multi-instance RunInstances)
  - resolves source account/region from the event
  - same account  -> Lambda execution role
  - other account -> allowlisted cross-account role via sts:AssumeRole
  - describes current tags; plans additions only
  - skips Auto Scaling managed instances (aws:autoscaling:groupName)
  - bounded concurrency: semaphore of 5 + reserved concurrency 5
  - ReportBatchItemFailures: only failed message IDs are retried
        |
        v
EC2 CreateTags / RDS AddTagsToResource (dry-run by default)
```

Directory layout:

```
cmd/tag-compliance-lambda/   Lambda entrypoint + AWS wiring
internal/config/             env-driven config (account->env maps, role allowlist)
internal/events/             CloudTrail/EventBridge parsing + createdby derivation
internal/tagger/             plan (preserve/conflict/skip) + apply (retry/backoff)
internal/handler/            SQS batch handler: concurrency, partial failures, cancellation
internal/awsclient/          SDK v2 EC2/RDS/STS clients, per-role credential cache
internal/testsupport/fakes/  in-memory ResourceClient for tests
fixtures/                    realistic EventBridge/CloudTrail payloads
terraform/modules/tag-pipeline/       queue+DLQ, rule, Lambda, IAM, alarms
terraform/modules/member-tagging-role/ per-member-account least-privilege role
terraform/example/           concrete 3-account example wiring
scripts/build.sh              offline build + zip packaging
```

## Tag semantics

Required tags (configurable via `REQUIRED_TAGS`):

- `environment` — from `ACCOUNT_ENVIRONMENTS` (account -> dev/qa/prod).
  Unmapped accounts fall back to `DEFAULT_ENVIRONMENT`; if that is also
  unset, the tag is omitted rather than written empty.
- `createdby` — derived from the CloudTrail caller identity:
  - assumed role: `assumed-role/<RoleName>/<session>`
  - IAM user: `user/<userName>`
  - unknown: `unknown`
- `managedby` — fixed value from `MANAGEDBY_VALUE`.

Rules enforced by the planner:

- Existing tags that already match are **preserved** (no API call).
- Existing tags that **disagree** are reported as conflicts in structured
  logs (`tag_conflict_reported`) and never overwritten. Conflicts do not fail
  the message — they are a policy signal, not a processing error.
- Missing resources (`InvalidInstanceID.NotFound`, `DBInstanceNotFound`, ...)
  are logged (`resource_not_found`) and skipped; the batch item succeeds.
- Instances tagged `aws:autoscaling:groupName` are skipped entirely
  (`skip_resource reason=auto-scaling-managed`).
- Re-delivery of the same event is a no-op once tags exist (idempotent).

## Dry run

`DRY_RUN` defaults to **true**. In dry-run the pipeline logs
`dry_run_would_apply` with the exact tags it would write and makes zero
CreateTags/AddTagsToResource calls. Set `DRY_RUN=false` only after reviewing
logs.

## Retry semantics

Two retry layers, deliberately separated:

1. **In-process (throttling/transient)** — `Applier` retries retriable errors
   (`ThrottleError`, `ThrottlingException`, `RequestLimitExceeded`, internal
   server errors, timeouts, connection resets) up to `MAX_ATTEMPTS` (default
   5) with exponential backoff (10ms base, doubling; early-exit on context
   cancellation). Non-retriable errors (permissions, invalid IDs) fail fast
   and are logged as `apply_failed_nonretriable` without failing the item.
2. **SQS redelivery (batch-item level)** — the Lambda uses
   `ReportBatchItemFailures`. Only message IDs whose processing returned a
   retriable error (or were unfinished at cancellation) appear in
   `batchItemFailures`; SQS redelivers just those after the visibility
   timeout. After `maxReceiveCount` (default 4) failures the message moves to
   the DLQ via the queue redrive policy.

Malformed messages (unparseable JSON, broken CloudTrail detail) and events
from accounts with no allowlisted role are **not** retried — they are logged
and the item succeeds, so poison messages cannot block the queue. EventBridge
target retries (3 attempts / 1h) cover delivery-side failures before the
queue is involved.

Cancellation: if the Lambda context is canceled (shutdown, timeout), in-flight
work aborts at the next checkpoint and all unfinished items are reported as
batch failures for later redelivery.

## Concurrency

- In-batch: a semaphore of `MAX_CONCURRENCY` (default 5) bounds parallel
  describe/apply work per invocation.
- Cross-invocation: Lambda `reserved_concurrent_executions = 5` and ESM
  `maximum_concurrency = 5` (see Terraform module).

## Structured logs

JSON via `log/slog` to stdout (CloudWatch). Key events: `config_loaded`,
`skip_malformed_message`, `no_cross_account_role`, `resource_not_found`,
`skip_resource`, `tag_conflict_reported`, `dry_run_would_apply`,
`tags_applied`, `apply_failed_nonretriable`, `batch_item_failed`. Every log
carries `eventId`/`account`/`region` context where available.

## IAM (least privilege)

Pipeline account (Lambda execution role):

- `sqs:ReceiveMessage/DeleteMessage/GetQueueAttributes/ChangeMessageVisibility`
  on the work queue only.
- `logs:CreateLogStream/PutLogEvents` on the function log group only.
- `sts:AssumeRole` on the **explicit allowlist** of member tagging roles —
  nothing else.
- `ec2:DescribeInstances/DescribeVolumes/CreateTags`,
  `rds:DescribeDBInstances/ListTagsForResource/AddTagsToResource` for
  same-account resources.

Member accounts (`modules/member-tagging-role`): trust only the pipeline
Lambda role ARN; grant only the describe/tag actions above. Queue policies
restrict SendMessage to the EventBridge rule ARN (`aws:SourceArn` condition)
and deny non-TLS.

## Event filtering

The EventBridge rule matches only
`source=aws.cloudtrail`, `detail-type=AWS API Call via CloudTrail`,
`eventName in [RunInstances, CreateVolume, CreateDBInstance]`. Anything else
never reaches the queue. The parser additionally drops non-CloudTrail
sources and unhandled event names defensively.

## Build and deployment

Local build (offline once modules are cached):

```
./scripts/build.sh        # CGO_ENABLED=0 linux/arm64 binary + zip in build/
```

Deployment (requires real AWS credentials — NOT performed here):

1. `terraform apply` the `tag-pipeline` module in the pipeline account
   (build the zip first; the module packages `build/tag-compliance-lambda.zip`).
2. Apply `modules/member-tagging-role` in each member account with
   `pipeline_role_arn` = the module's `lambda_role_arn` output; add the
   resulting role ARNs to `cross_account_role_arns` /
   `cross_account_role_accounts`.
3. Verify dry-run logs, then set `dry_run = false`.
4. Point CloudTrail event delivery at the default event bus (management events
   are on by default); the rule subscribes to the bus automatically.

See `terraform/example/main.tf` for a concrete 3-account wiring.

## Operational recovery

- **DLQ backlog**: alarm `*-dlq-messages` fires when any message lands on the
  DLQ. Inspect the message body (it is the full CloudTrail event), fix the
  cause (permissions, malformed event, missing role), then redrive:
  `aws sqs start-message-move-task --source-arn <dlq> --destination-arn <queue>`
  or copy bodies back manually. The pipeline is idempotent, so redriving
  events for already-tagged resources is safe (no-op).
- **Stuck queue**: `*-queue-age` alarm (oldest message > 15 min) means the
  Lambda is failing or throttled; check `*-lambda-errors` /
  `*-lambda-throttles` and CloudWatch logs for `batch_item_failed` reasons.
- **Bad deploy**: previous Lambda version remains; roll back with
  `aws lambda update-alias`/version pinning, or redeploy the prior zip.
- **Accidental tag writes**: tags are additive only; conflicts are never
  overwritten. Roll back by removing the specific keys the pipeline wrote
  (`managedby`, plus `createdby`/`environment` only if the pipeline added
  them — check `tags_applied` logs).
- **Cross-account role removed**: events for that account are skipped and
  logged (`no_cross_account_role`), not failed; re-add the role to the
  allowlist and redrive from the DLQ if the messages expired.

## Limitations

- Only EC2 RunInstances/CreateVolume and RDS CreateDBInstance are handled;
  extending means adding an event name + resource kind mapping (parser and
  `kindFor`).
- Tag conflicts are reported, not auto-remediated; a follow-up enforcement
  mode could overwrite or open tickets.
- `createdby` reflects the API caller, not downstream automation; ASG-launched
  instances are skipped rather than attributed to the ASG.
- No deduplication store: SQS at-least-once duplicates are handled by
  idempotent tag merges, but Describe calls repeat per duplicate.
- Single-region-per-event processing; a resource created in one region is
  only tagged in that region (correct for these event types).
- The Lambda credential cache assumes assumed-role sessions outlive a batch
  invocation (true for batches << 1h); very long warm invocations could use
  stale credentials — the SDK provider refreshes on 403/expiry in production
  use via stscreds, which we wire but do not exercise offline.
- RDS `AddTagsToResource` performs a Describe to resolve the ARN first; this
  doubles API calls for RDS tagging.

## Tests

Offline unit/integration tests (no AWS access):

```
go test -race ./...
```

Covered: multi-instance RunInstances parsing, volume/DB parsing, malformed
and unrelated events, createdby derivation (assumed role / IAM user),
tag preservation + conflict reporting, ASG skip, missing resources, dry-run,
throttling retry/exhaustion, non-retriable fast-fail, cancellation, bounded
concurrency (observed max <= configured), **concurrent duplicate delivery**
(4 concurrent batches x 2 copies of the same event; asserts each required tag
appears exactly once), and **mixed batches** (success + throttled failure +
malformed + unrelated; asserts only the throttled ID is reported).

## Checks run (all offline)

- `gofmt -l .` — clean
- `go vet ./...` — clean
- `go test -race ./...` — all packages pass
- `./scripts/build.sh` — linux/arm64 binary + zip produced
- `terraform fmt -recursive -check` — clean
- `terraform init -backend=false` + `terraform validate` — pass for
  `modules/tag-pipeline`, `modules/member-tagging-role`, and `example`