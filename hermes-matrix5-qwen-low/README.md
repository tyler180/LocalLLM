# tag-enforcer: AWS Multi-Account Tag Compliance Pipeline

A reference implementation of an infrastructure-engineering benchmark:
CloudTrail API events flow through EventBridge into SQS and are consumed by a
Go Lambda (AWS SDK v2) that enforces a tag policy on newly created resources
across multiple AWS accounts. Shipped with reusable Terraform modules, a
concrete example, realistic fixtures, and offline unit tests.

Everything runs and is tested **locally only**: `go test -race ./...` never
touches AWS. Terraform is validated with `init -backend=false` + `validate`;
no deployment is performed or implied by this repository.

## Architecture

```
CloudTrail management events
        |
        v
EventBridge rule (filters: RunInstances, CreateVolume, CreateDBInstance)
        |
        v
SQS main queue  <--redrive-->  DLQ (14-day retention, maxReceiveCount=4)
        |
        v  (Lambda event source mapping, ReportBatchItemFailures)
Go Lambda (custom runtime provided.al2023, AWS SDK v2)
        |
        +-- same account: base credentials
        +-- member account: STS AssumeRole -> allowlisted TagEnforcementRole
        |
        v
DescribeTags -> policy evaluation -> CreateTags / AddTagsToResource
```

Pipeline stages (all in `internal/`):

- `events` — parses the EventBridge envelope and wrapped CloudTrail detail;
  extracts resource IDs (handles `RunInstances` returning **multiple**
  instances via `instancesSet`), resolves source account
  (`recipientAccountId`, falling back to the caller ARN) and region, derives
  `createdby` from the caller identity including assumed roles
  (`assumed-role/<Role>/<session>`), and detects ASG-launched instances from
  the `aws:autoscaling:groupName` tag in the request.
- `policy` — enforces required tags `managedby` and `createdby`, derives
  `environment` strictly from the account-to-environment mapping
  (dev/qa/prod, validated at config load). Existing **valid** tags are
  preserved; conflicting values are **reported as conflicts, never
  overwritten**. Auto Scaling-managed resources are skipped entirely.
- `awsapi` — narrow `TagClient` interface (DescribeTags/ApplyTags) with EC2
  and RDS implementations plus a role-resolving `AccountTagClients` that
  caches per account+region clients and enforces a role-name allowlist.
- `pipeline` — orchestration: bounded concurrency, cancellation, dedupe,
  failure classification.
- `handler` — Lambda SQS adapter producing partial batch item failures.

## Configuration (environment variables)

| Variable | Default | Meaning |
|---|---|---|
| `TAGPIPE_DRY_RUN` | `true` | Plan and log tag changes without calling mutating APIs |
| `TAGPIPE_MAX_CONCURRENCY` | `5` (hard ceiling) | Parallel resources per invocation |
| `TAGPIPE_ACCOUNT_ENV_JSON` | `{}` | `{"<account-id>": "dev|qa|prod"}` mapping |
| `TAGPIPE_ALLOWED_ROLES` | `TagEnforcerRole` | Comma-separated assume-role allowlist |
| `TAGPIPE_ASSUME_ROLE_NAME` | `TagEnforcerRole` | Role assumed in member accounts |
| `TAGPIPE_SESSION_NAME` | `tag-enforcer` | STS session name |
| `TAGPIPE_OWN_ACCOUNT` | resolved via STS | Pipeline's own account |
| `TAGPIPE_MANAGED_BY_DEFAULT` | `platform-tagging` | Fallback `managedby` value |
| `TAGPIPE_DEDUPE_TTL_SECONDS` | `900` | Duplicate-suppression window |

Dry-run defaults to **true** so the stack can be deployed and observed before
any mutation happens; flip to `false` only after reviewing `dry_run_plan`
log lines.

## Retry semantics

- **Permanent failures** (malformed JSON, unsupported event type, resource
  already deleted, unresolvable source account): logged as
  `permanent_failure` / `resource_missing_skipped` and the message is
  **acknowledged** (removed from the queue). Redelivery cannot help.
- **Transient failures** (AWS throttling, network errors, AssumeRole
  failures, unmapped account): returned in `batchItemFailures` so SQS
  redelivers just those messages. After `maxReceiveCount` (default 4) the
  message moves to the DLQ. The dedupe key is released on transient failure
  so redelivery reprocesses the whole message.
- **Duplicates**: SQS is at-least-once and EventBridge may redeliver; a
  content-hash dedupe cache (TTL 15 min) suppresses repeats. Concurrent
  duplicate deliveries race safely — exactly one is processed (tested with
  `-race`).
- **Partial batches**: the ESM uses `ReportBatchItemFailures`; one bad
  message never forces reprocessing of its batch-mates (tested).
- **Cancellation**: Lambda shutdown cancels the context; in-flight work stops
  and unfinished messages are reported as failures for redelivery (tested).
- **Throttling**: the pipeline does not retry in-process; it relies on SQS
  redelivery with visibility timeout (300s) > Lambda timeout (120s). Cluster
  concurrency is bounded by ESM `maximum_concurrency = 4` and in-process
  concurrency of 5.

## Operational recovery

1. **DLQ non-empty alarm fires**: inspect messages in `tag-enforcement-dlq`
   (14-day retention). Common causes: member role missing/renamed, account
   not in `TAGPIPE_ACCOUNT_ENV_JSON`, persistent throttling.
2. Fix the root cause, then redrive:
   `aws sqs start-message-move-task --source-arn <dlq-arn> --destination-arn <queue-arn>`
3. **Resources created while the pipeline was down**: events older than queue
   retention (4 days) are gone; re-scan with
   `aws resourcegroupstaggingapi get-resources` or a tag-policy scanner and
   re-tag manually, or replay from the CloudTrail-to-S3 trail.
4. **Dry-run to production cutover**: set `TAGPIPE_DRY_RUN=false`, redeploy,
   watch `tags_applied` log lines and the DLQ alarm for one business day.

## Building, testing, deploying

```sh
make test        # go test -race ./...  (fully offline, no AWS calls)
make vet         # go vet ./...
make fmt         # gofmt + terraform fmt -recursive
make package     # cross-compiles linux/arm64 and zips for Lambda

cd examples/single-account
terraform init -backend=false
terraform validate
terraform plan   # requires real AWS credentials; NOT run here
```

Member accounts: deploy `modules/tag-enforcement`'s member-role template (or
copy `iam.tf`'s `aws_iam_role.member` block) in each account, trusting the
pipeline account, then add the account to `TAGPIPE_ACCOUNT_ENV_JSON`.

## Limitations

- Tag APIs (`CreateTags`, `AddTagsToResource`) and their describe counterparts
  do not support resource-level IAM scoping, so tag permissions use `*`
  resources; the real boundary is the member-account role trust policy plus
  the pipeline's role allowlist.
- The dedupe cache is per-Lambda-instance and in-memory: it suppresses the
  common burst duplicates but not duplicates routed to different instances
  after scale-out. SQS redelivery after a completed batch is still possible
  in rare crash windows; tagging is idempotent so the impact is a no-op.
- RDS `CreateDBInstance` events are handled by DB identifier; snapshot-restore
  and blue/green deployments are out of scope.
- Only management events matching the EventBridge pattern are seen; API calls
  in regions without the trail/EventBridge integration will not be captured.
- `environment` is enforced from the account mapping only; a resource whose
  account is unmapped causes a retryable failure until the mapping is fixed
  (deliberate: silent untagging would defeat the policy).

## Layout

```
cmd/tag-enforcer/        Lambda entrypoint
internal/config/         env-driven configuration
internal/events/         CloudTrail/EventBridge parsing
internal/policy/         tag policy engine
internal/awsapi/         AWS SDK v2 clients, role resolution
internal/pipeline/       orchestration, dedupe, failure classification
internal/handler/        Lambda SQS adapter (partial batch failures)
modules/tag-enforcement/ reusable Terraform module
examples/single-account/ concrete example deployment
fixtures/                realistic CloudTrail event payloads for tests
```