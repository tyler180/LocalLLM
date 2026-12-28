# AWS Multi-Account Tag Compliance Pipeline

A benchmark infrastructure project: CloudTrail management events flow through
EventBridge into SQS, and a Go Lambda (AWS SDK Go v2) enforces required tags
on resources created by `RunInstances`, `CreateVolume` and `CreateDBInstance`
across multiple AWS accounts.

Everything here is validated **locally and offline**: unit tests use fakes,
Terraform is `init -backend=false` + `validate` clean, and no AWS API is ever
contacted by the test suite.

## Architecture

```
                CloudTrail management events (all regions)
                              |
                              v
                  EventBridge default event bus
        (rule filters: aws.ec2 / aws.rds, eventName in
         RunInstances | CreateVolume | CreateDBInstance)
                              |
                              v
                 SQS standard queue  <---- redrive ----+
                  (long poll, visibility 300s)         |
                              |                  +------+
                              v                  |
                   Lambda event source mapping  |  DLQ (14d retention)
                   (batch=10, ReportBatch-      |  alarm: messages > 0
                    ItemFailures, reserved      |
                    concurrency = 5)            |
                              |                  |
                              v                  |
                   Go Lambda (SDK v2) -----------+
                     |  parse event (raw or EventBridge envelope)
                     |  resolve account (resource ARN > recipientAccountId)
                     |  resolve region (awsRegion)
                     |  dedup by eventID (in-memory TTL)
                     |  skip Auto Scaling-managed launches
                     |  plan tags: preserve existing, report conflicts
                     |  dry-run => log only; enforce => CreateTags /
                     |               AddTagsToResource (via assumed role
                     |               for allowlisted member accounts)
                     v
              CloudWatch Logs (structured JSON)
```

### Required tags

| Tag           | Source                                                        |
|---------------|---------------------------------------------------------------|
| `environment` | account -> env mapping (`TAG_ACCOUNT_ENV_MAP`, dev/qa/prod)   |
| `managedby`   | `TAG_MANAGEDBY_VALUE` (default `platform-team`)               |
| `createdby`   | derived from the CloudTrail caller identity                   |

`createdby` derivation handles assumed roles by unwrapping
`userIdentity.sessionContext.sessionIssuer`: an assumed role issued by an IAM
user records `iam-user/<name>`; issued by another role, `iam-role/<name>`;
with no issuer info it falls back to the assumed role's own name. Plain IAM
users become `iam-user/<name>`, root becomes `root-account`.

### Safety semantics

- **Dry-run is the default** (`TAG_DRY_RUN` unset => true). The pipeline logs
  the exact tags it would add and writes nothing.
- **Existing tags are never overwritten.** A conflicting value on a required
  key is logged as a `tag conflict` warning and preserved. Merging is
  additive-only.
- **Allowlisted cross-account roles only.** Member accounts not present in
  `TAG_MEMBER_ROLES` are skipped with a warning (message acked, no retry).
  The hub account is tagged with the Lambda execution role directly.
- **Auto Scaling-managed launches are skipped** (detected via the
  `aws:autoscaling:groupName` tag specification on `RunInstances`).

## Retry semantics

Three distinct failure tiers:

1. **In-function retries (transient AWS errors).** Throttling,
   `RequestLimitExceeded`, `InternalError`, service-unavailable and network
   errors are retried up to `TAG_MAX_RETRIES` (default 3) times with
   exponential backoff from `TAG_RETRY_BASE_BACKOFF_MS` (default 250ms, with
   jitter). Success within the batch means the message is deleted.
2. **Partial batch failures (everything else).** Any error that survives
   retries, plus permanent errors (e.g. `AccessDenied`), is reported back via
   SQS `ReportBatchItemFailures` for exactly that message. SQS redelivers it
   after the visibility timeout; other messages in the batch are unaffected
   and already deleted.
3. **DLQ redrive.** After `maxReceiveCount` (default 4) receives, the message
   moves to the DLQ, where it is retained 14 days and alarmed on. Redrive is
   manual (see Operational recovery).

Messages that will *never* succeed are acked, not retried: malformed JSON,
unsupported event names, failed API calls (`errorMessage` present), events
from unmapped/unallowlisted accounts, and resources that no longer exist
(`InvalidVolume.NotFound`, `DBInstanceNotFound`, empty `DescribeInstances`).

Duplicate delivery (SQS is at-least-once; the same event can arrive
concurrently from multiple invocations) is handled two ways: an in-memory
eventID dedup cache (TTL `TAG_DEDUP_TTL_SECONDS`, default 600s) suppresses
repeats inside a warm container, and tagging is idempotent by construction
(additive merge + overwrite semantics of `CreateTags`), so duplicates across
containers are safe. The test suite exercises concurrent duplicate delivery
under `-race`.

Concurrency is bounded at two levels: reserved concurrency on the function
(default 5) and an in-function worker semaphore (default 5). Context
cancellation (Lambda shutdown) fails remaining messages back to the queue
rather than dropping them.

## Layout

```
cmd/tag-compliance-lambda/   Lambda entrypoint (wiring only)
internal/config/             env-var configuration (testable seam)
internal/cloudtrail/         event parsing (raw + EventBridge envelope)
internal/policy/             required-tag policy, merge, createdby derivation
internal/awsapi/             SDK v2 wrappers, error classification,
                             allowlisted cross-account role assumption
internal/pipeline/           SQS batch handler: dedup, concurrency, retries,
                             partial failures, structured logging
testdata/                    realistic CloudTrail event fixtures
modules/tag-pipeline/        reusable hub module (queue, DLQ, rule, Lambda,
                             ESM, IAM, alarms)
modules/member-tag-role/     reusable member-account tagging role (hub-only
                             trust, optional ExternalId)
examples/multi-account/      concrete example: hub + two member accounts
Makefile                     build / test / lambda packaging
```

## Build and test (offline)

```sh
make test        # unit tests, fakes only, no AWS needed
make test-race   # race detector
make vet
make fmt-check
make lambda      # cross-compiles linux/arm64 bootstrap + zips it
```

## Deployment

1. Build the package: `make lambda` (produces
   `build/tag-compliance-lambda.zip`, expected by the example's
   `lambda_zip_path`).
2. Deploy member roles first (each into its member account, or via aliased
   providers as the example shows):

   ```sh
   cd modules/member-tag-role   # or use examples/multi-account
   terraform init
   terraform apply -var project=tag-pipeline -var environment=dev \
     -var hub_account_id=<hub-account-id> -var external_id=<secret>
   ```

3. Deploy the hub pipeline in the hub account:

   ```sh
   cd examples/multi-account
   cp terraform.tfvars.example terraform.tfvars   # edit account IDs
   terraform init
   terraform plan    # review: dry_run = true by default
   terraform apply
   ```

4. Watch the logs, confirm planned tags look right:

   ```sh
   aws logs tail /aws/lambda/tag-pipeline-prod-tag-compliance --follow
   ```

5. Flip to enforcement once satisfied: set `dry_run = false` in tfvars and
   re-apply.

Notes:
- The pipeline relies on CloudTrail **management events** reaching the
  EventBridge default bus (default for every account with a trail, or the
  default bus receives all management events automatically in an account
  with EventBridge enabled). No trail-to-bus configuration is created by this
  module on purpose; wire it per your org's trail strategy.
- `visibility_timeout_seconds` (300) must exceed `lambda_timeout_seconds`
  (120) or messages can be redelivered while still in flight.
- The example uses placeholder `OrganizationAccountAccessRole` ARNs for the
  member providers; substitute your org's bootstrap/deployment role.

## Operational recovery

**DLQ investigation.** The `dlq-not-empty` alarm fires when anything lands on
the DLQ. Inspect a failed message:

```sh
aws sqs receive-message --queue-url <dlq-url> --max-number-of-messages 5 \
  --visibility-timeout 60 --message-attribute-names All
```

Common causes and fixes:
- `AccessDenied` from a member account: the role was deleted or the trust
  policy no longer matches (check ExternalId, hub account ID). Re-deploy the
  member role, then redrive.
- Poison message (malformed event that still parses but always errors): fix
  or delete the message; it will never succeed.
- Persistent throttling at scale: raise `max_receive_count` or slow the
  producer; redrive after the burst passes.

**Redrive after fixing the cause:**

```sh
aws sqs start-message-move-task --source-arn <dlq-arn> \
  --destination-arn <main-queue-arn>
```

(The redrive policy is already attached; `start-message-move-task` only
applies when you removed it. With the default policy, messages simply stop
arriving after maxReceiveCount — use a receive-message + send-message loop
script or the console "Redrive" action to pull them back.)

**Tag conflicts.** `tag conflict` warnings name the resource, key, existing
and desired values. Existing values win by design. To remediate, either
change the resource's tag out-of-band or adjust the mapping/`managedby`
configuration, then re-trigger (the pipeline is additive; re-sending the
CloudTrail event re-plans cleanly).

**Backlog.** The `iterator-age` alarm fires when the oldest message exceeds
`iterator_age_alarm_seconds` (default 900). Check Lambda errors/throttles
alarms, reserved concurrency, and member-role assumption latency. The queue
retains messages 4 days, so transient outages recover by themselves; only
sustained backlog beyond that loses events.

**Rollback.** `terraform destroy` on the hub module removes queue, rule,
Lambda and IAM. Member roles are independent and can be left in place. Tags
already applied are never reverted by this pipeline (it only adds).

## Limitations

- **In-memory dedup only.** The eventID cache lives in one Lambda
  container. Across containers, duplicates are absorbed by idempotent
  additive tagging rather than suppressed. A DynamoDB-backed dedup would be
  the production hardening step.
- **At-most-once within a batch for non-retryable errors.** A permanent
  failure is reported for redelivery, but if the DLQ is ignored, the event is
  eventually lost after retention expires.
- **No resource-existence reconciliation.** Resources that vanish between
  event delivery and tagging are logged and acked; there is no periodic
  sweep for already-created-but-untagged resources.
- **EC2/RDS tag actions are account-wide** in IAM (tag APIs don't support
  meaningful resource-level scoping for create-time calls); the security
  boundary is the hub-only trust policy on member roles plus the queue
  policy scoping who can enqueue.
- **Single-region deployment** of the pipeline itself; it processes events
  from all regions but runs in one.
- **Standard queues only** (no FIFO ordering guarantees needed, but ordering
  is not preserved across redelivery).
- **RDS tagging uses the instance identifier**, not the full ARN, for
  `AddTagsToResource`; cross-region read replicas are not handled.