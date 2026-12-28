# AWS Multi-Account Tag Compliance Pipeline

CloudTrail API events → EventBridge → SQS → Go Lambda (AWS SDK v2) that
enforces a tag policy on newly created AWS resources across multiple
accounts.

Supported create APIs:

| Service | Event            | Resources handled                     |
|---------|------------------|---------------------------------------|
| EC2     | `RunInstances`   | every instance in `instancesSet.items` (multi-instance batches) |
| EC2     | `CreateVolume`   | the created EBS volume                |
| RDS     | `CreateDBInstance` | the created DB instance             |

Everything here runs and is tested **locally and offline**: no AWS
credentials are read, no live AWS APIs are contacted, and nothing is
deployed by the test suite.

## Architecture

```
 member account A            member account B              pipeline account
 ─────────────────           ─────────────────             ─────────────────
 CloudTrail mgmt events       CloudTrail mgmt events
        │ (default event bus)       │
        ▼                            ▼
 EventBridge rule              EventBridge rule
 (source: aws.ec2/aws.rds,      (same pattern)
  detail.eventName: RunInstances|CreateVolume|CreateDBInstance)
        │                            │
        └────────── SQS target ──────┘
                       │
                       ▼
              central SQS queue  ──redrive(maxReceiveCount=4)──▶  DLQ + alarm
                       │
                       ▼
        Lambda ESM (batch=10, ReportBatchItemFailures,
                   max concurrency 5)
                       │
                       ▼
              Go Lambda (SDK v2)
              1. parse EventBridge envelope
              2. resolve account + region + caller
              3. evaluate tag policy (dry-run by default)
              4. fetch existing tags (DescribeTags / ListTagsForResource)
              5. assume allowlisted member role when cross-account
              6. CreateTags / AddTagsToResource
                 structured logs, per-message success/failure
```

### Components

- `internal/events` — pure parser: EventBridge envelope → CloudTrail
  detail → typed `Event` with resources, caller identity (assumed-role
  aware), requested tags, account and region resolution.
- `internal/policy` — pure tag-policy engine: required tags, environment
  from account mappings, cross-account role allowlist, conflict
  detection, ASG skip, dry-run. No AWS calls.
- `internal/awsapi` — narrow EC2/RDS/STS interfaces plus SDK v2
  implementations; error classification into throttling / not-found /
  other.
- `internal/pipeline` — orchestration: bounded concurrency (default 5),
  dedupe window, retry with jittered backoff, cancellation, partial
  batch results.
- `cmd/tag-compliance-lambda` — Lambda entrypoint; maps SQS records to
  `SQSEventResponse.BatchItemFailures`.
- `terraform/modules/tag-pipeline` — central stack: queue + DLQ +
  redrive, queue policy (EventBridge ingest scoped by
  `aws:SourceAccount`), Lambda, IAM execution role, ESM with partial
  failure reporting, alarms.
- `terraform/modules/member-events` — per-member stack: filtered
  EventBridge rule, rule DLQ, cross-account tagging role (trust limited
  to the pipeline account's Lambda).
- `terraform/examples/*` — concrete two-account example.

### Tag policy semantics

- Required tags (default): `managedby`, `createdby`.
- `environment` is enforced from `account_mappings`
  (account ID → `dev|qa|prod`). Accounts without a mapping are skipped
  with an `unmapped_account` violation (or allowed through with
  `allow_unmapped_accounts`, still without an environment tag).
- `createdby` is derived from the CloudTrail caller:
  - assumed role → `assumed-role/<RoleName>/<SessionName>` (falls back to
    the raw principal ARN when the session cannot be parsed);
  - IAM user → `iam-user/<name>`;
  - service invocation → `service/<invoking-service>`;
  - otherwise the principal ARN or `account/<id>`.
- Existing tags are **preserved**: a tag whose existing value equals the
  desired value is left untouched; a tag whose value differs is reported
  as a `tag_conflict` violation and the existing value is kept. The
  pipeline never overwrites tags it did not create.
- Resources already carrying `aws:autoscaling:groupName` are skipped
  (`autoscaling_managed`) — Auto Scaling owns their tags.
- **Dry-run is the default.** With `dry_run: true` (or env `TAG_DRY_RUN`)
  the pipeline plans, logs, and reports but never calls a write API.

## Retry semantics

| Condition | Behaviour |
|---|---|
| Throttling (`ThrottlingException`, `SlowDown`, `TooManyRequestsException`, `TransactionInProgressException`, wrapped `ErrThrottling`) | In-process retry up to `maxWriteAttempts` (4) with exponential backoff (base 200 ms, cap 5 s, jitter 0.5–1.25×). Context is checked before every sleep and attempt. If exhausted, the SQS item is reported as a failure → SQS redelivers after the visibility timeout, up to `maxReceiveCount`, then the message lands on the DLQ. |
| Missing resource (`InvalidVolume.NotFound`, `DBInstanceNotFound*`, `InvalidInstanceID.NotFound`, wrapped `ErrResourceNotFound`) | Permanent failure. The resource vanished between the API call and tagging; retrying cannot help. Item fails → DLQ after redrive budget. |
| Malformed / unsupported message | Parse errors and unsupported event names fail the item permanently (no retries); genuinely unsupported event types are acked and skipped (`unsupported_event`) so they never hit the DLQ. |
| Duplicate delivery (SQS at-least-once) | In-memory dedupe keyed by message ID with a 10-minute TTL. A redelivered message inside the window is acked as `duplicate` without re-processing. Across Lambda instances/warm starts this window does not persist — see Limitations. |
| Cancellation | A cancelled context aborts in-flight work between attempts; all unfinished items are reported retryable. |
| Partial batch failure | The ESM uses `ReportBatchItemFailures`; only failed message IDs are returned, so successful messages are never reprocessed. |

Concurrency is bounded two ways: the ESM `maximum_concurrency` (default
5) caps concurrent invocations, and `TAG_MAX_CONCURRENCY` (default 5)
caps parallel resource processing inside one invocation.

## Layout

```
cmd/tag-compliance-lambda/   Lambda entrypoint
internal/events/             EventBridge/CloudTrail parser (+ testdata fixtures)
internal/policy/             tag policy engine
internal/awsapi/             AWS SDK v2 clients + error classification
internal/pipeline/           batch orchestration
terraform/modules/           reusable modules (tag-pipeline, member-events)
terraform/examples/          concrete multi-account example
scripts/build-lambda.sh      build + package the Lambda zip
config/policy.example.json   example policy document
```

## Build and test (offline)

```sh
gofmt -l .                    # must print nothing
go vet ./...
go test -race ./...
terraform fmt -recursive
./scripts/build-lambda.sh     # produces dist/tag-compliance-lambda.zip
```

The test suite is fully offline: the pipeline is exercised against fake
EC2/RDS clients (no network, no credentials). It covers multi-instance
RunInstances, volumes, RDS, ASG skip, malformed and unsupported messages,
mixed success/failure batches, throttling retry-then-succeed and retry
exhaustion, missing resources, bounded concurrency, cancellation, dry-run,
and concurrent duplicate delivery of the same message.

## Deployment

Requires real AWS credentials and network access — this repository was
built and verified offline and has **not** been deployed.

1. Build the package: `./scripts/build-lambda.sh`.
2. Pipeline account:
   ```sh
   cd terraform/examples/multi-account-pipeline
   terraform init
   terraform plan    # review: queue policy, IAM, alarms, dry_run=true
   terraform apply
   ```
3. Each member account (repeat per account, using that account's
   credentials/profile):
   ```sh
   cd terraform/examples/multi-account-member
   terraform init
   terraform apply -var pipeline_queue_arn=<pipeline stack output> \
                    -var pipeline_account_id=<pipeline account id>
   ```
   Take the `tagging_role_arn` output and add it to the policy's
   `cross_account_role_arns` **and** to the pipeline stack's
   `cross_account_role_arns` variable (IAM assume-role grant), then
   re-apply the pipeline stack.
4. Watch the dry-run logs for a review period, then flip
   `dry_run` to `false` in the policy JSON (and `TAG_DRY_RUN` in the
   Lambda environment if set) and redeploy the policy.

State backend: the example ships with the S3 backend commented out; pick
your own bucket/key. Never commit state.

## Operational recovery

- **DLQ alarm fires** (`tag-compliance-dlq-not-empty`): read the failed
  messages (`aws sqs receive-message --queue-url <dlq>`), classify by the
  structured log `detail` field, fix the root cause (permissions, missing
  role allowlist entry, malformed producer), then redrive:
  `aws sqs start-message-move-task --source-arn <dlq-arn> --destination-arn <queue-arn>`.
  Redrive in batches; the pipeline dedupes by message ID, so accidental
  double-redrive within 10 minutes is a no-op.
- **Queue backlog alarm**: check Lambda errors/throttles and the ESM
  `maximum_concurrency`; raise it only after confirming downstream EC2/RDS
  API quota headroom.
- **Stuck cross-account tagging**: verify the member role trust policy
  allows the pipeline Lambda's account, and that the role ARN appears in
  both the policy allowlist and the Lambda IAM role.
- **Policy change**: edit `policy_json` in the pipeline stack (or the
  `TAG_POLICY_JSON` env var), redeploy. Policy parsing failures at init
  crash the Lambda fast (fail-closed) rather than running with defaults.
- **Accidental tag writes during dry-run investigation**: dry-run never
  writes; conflicts are reported, never overwritten, so no automated
  rollback is needed for policy mistakes.

## Limitations

- **Dedupe is per-instance and in-memory.** SQS at-least-once delivery can
  still reprocess a message on a different Lambda instance or after a cold
  start within the 10-minute window. Tagging is idempotent (CreateTags
  with identical keys/values is a no-op in AWS), so duplicates are
  harmless, but the dedupe window shrinks effective protection.
- **Eventual consistency.** CloudTrail → EventBridge → SQS delivery can
  lag seconds to minutes; the resource may not be immediately visible to
  `DescribeTags`. Not-found errors are treated as permanent failures
  rather than retried, which can drop tagging for a resource that was
  genuinely missing at processing time.
- **Create-time only.** The pipeline tags resources at creation. Drift
  (tags removed later) is not corrected; run a separate periodic
  reconciler for that.
- **No KMS/SSE on queues** in the reusable modules; add
  `kms_master_key_id`/`sse_configuration` if your compliance baseline
  requires encrypted queues (the code path is unaffected).
- **RDS tag API differences**: RDS uses `ListTagsForResource` /
  `AddTagsToResource` with ARNs; the pipeline resolves the DB ARN from
  the CloudTrail response and falls back to identifier-based construction.
- **Lambda packaging** assumes `provided.al2023` on arm64; change
  `LAMBDA_ARCH` / runtime if your baseline differs.
- Terraform examples use placeholder account IDs (`111111111111`,
  `222222222222`, `333333333333`) — replace before any real apply.
