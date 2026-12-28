# Tag Compliance Pipeline

An AWS multi-account tag-compliance pipeline: CloudTrail API-call events are
delivered by EventBridge to SQS, and a Go Lambda (AWS SDK v2) enforces tagging
policy on newly created EC2 and RDS resources.

Everything in this repository is built and tested **locally and offline**.
No AWS credentials are read, no live AWS APIs are contacted, and nothing is
deployed. `terraform init -backend=false` and `terraform validate` are the
furthest Terraform operations performed.

## What it does

For each CloudTrail event naming a resource-creation API call:

- **RunInstances** (including multiple instances in one call), **CreateVolume**
  and **CreateDBInstance** are handled. Instance/volume/DB identifiers come
  from the event's `responseElements`, so only resources that were actually
  created are processed.
- The **source account and region** are resolved from the event identity and
  `awsRegion`. For assumed-role calls the account is the role's account (the
  account where the resource was created), and the role must be on the
  configured **cross-account allowlist** or the event is dropped permanently.
- **`createdby` is derived from the caller**, including assumed roles:
  `role/<role-name>:<session-name>`, `user/<iam-user>`, `root`, etc.
- **`environment` is enforced from configurable account mappings**
  (e.g. `111122223333=dev,444455556666=prod`). An unmapped account is a
  permanent drop, not a retry.
- **`environment`, `managedby` and `createdby` are required** on every created
  resource (`managedby` falls back to a configurable default; additional
  required keys can be configured).
- **Existing valid tags are preserved.** If a tag already exists with a
  different value than policy wants, the pipeline keeps the existing value and
  emits a structured `conflict` log; it never overwrites.
- **Auto Scaling-managed resources are skipped** (detected via
  `aws:autoscaling:*` tags on the creation event).
- **Dry-run is the default**: the pipeline computes and logs the exact tag plan
  without making any mutating API call. Set `TAGPIPE_DRY_RUN=false` (or the
  Terraform `dry_run` variable) to enforce.

## Architecture

```
CloudTrail (management events)
   |
   v
EventBridge rule (filtered: aws.ec2/aws.rds, RunInstances/CreateVolume/CreateDBInstance)
   |  sqs:SendMessage (queue policy scoped to the rule + account)
   v
SQS main queue  --(maxReceiveCount exceeded)-->  DLQ (14-day retention, alarmed)
   |
   v  Event Source Mapping (batch=10, ReportBatchItemFailures, max 4 retries)
Go Lambda (cmd/processor, SDK v2)
   |- internal/events      CloudTrail/EventBridge parsing, identity normalization
   |- internal/compliance  tag policy engine (desired tags, conflicts, ASG skip)
   |- internal/awsclient   TagAPIClient interface: SDK v2 impl + offline fake
   |- internal/processor   SQS batch handling: dedupe, partial failures, logs
   |- internal/config      env/file configuration with validation
```

Cross-account tagging: the Lambda assumes allowlisted roles
(`allowed_assumed_role_arns`) via STS for target accounts other than its own;
clients are cached per account. The Lambda execution role's IAM policy grants
only `ec2:CreateTags/DescribeTags`, `rds:AddTagsToResource/ListTagsForResource`,
`sts:AssumeRole` (restricted to the allowlist), queue-attribute reads and
CloudWatch Logs writes.

## Retry semantics

- The event source mapping uses **`ReportBatchItemFailures`**: only messages
  whose processing failed are returned as `batchItemFailures`; successful
  messages are deleted from the queue and never reprocessed.
- **Retryable** failures (throttling, transient AWS errors, context
  cancellation) become batch-item failures. Lambda/SQS redelivers them.
  Throttling on the tag APIs is additionally retried in-process with
  exponential backoff (base `TAGPIPE_THROTTLE_BACKOFF`, default 2s, 3 attempts)
  before the message is failed back to the queue.
- **Permanent** failures (malformed JSON, unsupported event, failed API call
  with `errorCode`, resource genuinely missing at tag time, non-allowlisted
  role, unmapped account) are logged and **acknowledged** — they are not
  retried and do not consume DLQ budget.
- After `queue_max_receive_count` (default 5) deliveries a message is
  redriven to the **DLQ**, which is alarmed (`dlq-not-empty`). DLQ messages
  require manual triage; see "Operational recovery" below.
- Duplicate deliveries of the same SQS `messageId` are deduplicated per Lambda
  instance within a 10-minute window. A failed message releases its dedupe
  claim so redelivery can retry it; a succeeded message is remembered so
  redelivery is a no-op.

## Configuration

Environment variables (or a JSON file via `TAGPIPE_CONFIG_FILE`; env wins):

| Variable | Default | Meaning |
|---|---|---|
| `TAGPIPE_ENVIRONMENT_BY_ACCOUNT` | required | `acct1=dev,acct2=prod` mappings |
| `TAGPIPE_ALLOWED_ROLE_ARNS` | empty | cross-account role ARNs the Lambda may assume |
| `TAGPIPE_REQUIRED_TAGS` | empty | extra required tag keys |
| `TAGPIPE_DEFAULT_MANAGEDBY` | empty | value applied when `managedby` missing |
| `TAGPIPE_DRY_RUN` | `true` | plan-only mode |
| `TAGPIPE_MAX_CONCURRENCY` | `5` | in-flight tag mutations (hard ceiling 5) |
| `TAGPIPE_THROTTLE_BACKOFF` | `2s` | base backoff for tag-API throttling |
| `TAGPIPE_LOG_JSON` | `true` | JSON structured logs to stdout |
| `TAGPIPE_PIPELINE_ACCOUNT_ID` | empty | own account; enables cross-account routing |

## Build, test, deploy (instructions)

Local checks (all pass offline):

```sh
gofmt -l .                    # expect no output
go vet ./...
go test -race ./...
terraform fmt -recursive      # under terraform/
cd terraform/modules/tag-pipeline && terraform init -backend=false && terraform validate
cd ../environments/example && terraform init -backend=false && terraform validate
```

Build the Lambda package:

```sh
./scripts/build-lambda.sh arm64   # or x86_64 -> dist/tag-processor.zip
```

Deploy (requires credentials; NOT performed in this repo):

```sh
cd terraform/environments/example
terraform init            # with your backend configured
terraform plan
terraform apply
```

The example module ships with `dry_run = true`. Review the `planned` log
lines in CloudWatch Logs, then flip `dry_run` to enforce.

## Operational recovery

1. **DLQ alarm fires** (`dlq-not-empty`): inspect messages
   (`aws sqs receive-message` against the DLQ URL output). Each message body
   is the original EventBridge event; the structured logs reference the same
   `eventID`/`message_id`.
2. **Fix the cause** (e.g. add the missing account mapping, allowlist the
   role, recreate the deleted resource) then **redrive** the DLQ back to the
   main queue: `aws sqs start-message-move-task --source-arn <dlq> --destination-arn <queue>`
   (or copy-paste individual messages). Dedupe prevents double-tagging if the
   original already succeeded.
3. **Stuck/behind pipeline** (`queue-age` alarm): check the ESM state
   (`aws lambda get-event-source-mapping`), Lambda `Errors`/`Throttles`
   metrics, and whether the function concurrency reservation is too low.
4. **Bad config rollout**: configuration is env-var driven; revert the
   Terraform variable and re-apply, or set `TAGPIPE_DRY_RUN=true` to freeze
   mutations while investigating.
5. **Tag conflicts**: `conflict`-status log lines name the resource, key and
   existing value. Resolve out-of-band (change the resource tag or the policy),
   since the pipeline deliberately never overwrites existing tags.

## Limitations

- **Dedupe is per-Lambda-instance and best-effort.** Two concurrent
  deliveries landing on different Lambda instances can both process the same
  message. Tag application is idempotent (existing equal values are no-ops),
  so the blast radius is duplicate work, not corruption. For exactly-once
  semantics you would need a durable dedupe store (e.g. DynamoDB) — out of
  scope here.
- **Tag state is read at process time.** If a resource is deleted between
  creation and processing, the pipeline logs `missing` and drops the message
  (not retryable).
- **RunInstances tag visibility** depends on tags being present in the
  CloudTrail event (`requestParameters.tagSet` / per-instance tag sets). Tags
  added after creation are not visible to the event and are handled only by
  the conflict/preservation logic on subsequent runs.
- **RDS identifiers** use the DB instance ARN from `responseElements` when
  present, else the identifier; ARN construction assumes the standard
  `arn:aws:rds:<region>:<account>:db:<id>` form.
- **EC2 `CreateTags` cannot be resource-scoped** in IAM, so the Lambda policy
  grants it on `*` (actions are otherwise minimal). RDS tagging is similarly
  action-scoped.
- The EventBridge rule filters on event names; it does not filter by
  `errorCode`, so failed API calls reach the Lambda and are dropped there as
  permanent no-ops.
- Single-region deployment per stack; multi-region requires one stack per
  region (the queue/Lambda are regional).

## Repository layout

```
cmd/processor/            Lambda entrypoint + cross-account STS wiring
internal/events/          CloudTrail/EventBridge event parsing
internal/compliance/      tag policy engine
internal/awsclient/       TagAPIClient: SDK v2 impl + offline fake
internal/processor/       SQS batch handling, dedupe, partial failures
internal/config/          configuration loading/validation
fixtures/                 realistic CloudTrail event samples used by tests
scripts/build-lambda.sh   cross-compiled Lambda zip build
terraform/modules/tag-pipeline/    reusable module (queues, DLQ, rule, Lambda, IAM, alarms)
terraform/environments/example/     concrete example deployment
```