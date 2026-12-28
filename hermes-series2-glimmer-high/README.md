# AWS Multi-Account Tag Compliance Pipeline

CloudTrail API events for EC2 `RunInstances`, EBS `CreateVolume`, and RDS
`CreateDBInstance` are filtered by EventBridge, queued in SQS, and consumed
by a Go Lambda (AWS SDK v2) that tags the newly created resources with
`environment`, `managedby`, and `createdby`. The Lambda reports partial
batch failures so only the failed messages in a batch are redelivered;
messages that exhaust `maxReceiveCount` go to a dead-letter queue.

This repository is built and tested entirely offline. No AWS credentials
were read, no live AWS API was called, and nothing was deployed or
applied during development. The Terraform is validated with
`terraform init -backend=false` + `terraform validate`, and the Lambda is
unit-tested against fake taggers with realistic EventBridge/CloudTrail
fixtures.

## Architecture

    Source account(s)
      CloudTrail (management events)
          |
          v
      EventBridge rule (this module, one per receiving region/account)
        source: aws.ec2, aws.rds
        detail-type: "AWS API Call via CloudTrail"
        detail.eventName: RunInstances, CreateVolume, CreateDBInstance
          |
          v
      SQS main queue  --(maxReceiveCount)-->  SQS DLQ
          |
          v  (event source mapping, ReportBatchItemFailures)
      Go Lambda (provided.al2023, bootstrap)
        - parse EventBridge envelope -> CloudTrail detail
        - resolve source account + region from the envelope/detail
        - environment from account mapping (dev/qa/prod)
        - createdby from userIdentity (assumed-role name, IAM user name, ...)
        - skip Auto Scaling launches
        - read existing tags; apply only missing required tags
        - preserve existing valid tags; log conflicts, do not overwrite
        - cross-account: AssumeRole only into allowlisted roles
          |
          v
      EC2 CreateTags / DescribeInstances / DescribeVolumes
      RDS AddTagsToResource / DescribeDBInstances / ListTagsForResource

## Behaviour

- **Multiple instances.** `RunInstances` may create several instances;
  each one is tagged independently. If one instance fails retryably,
  the whole SQS message is reported as a batch-item failure (SQS
  redelivers the message; already-tagged instances see their tags and
  are no-ops).
- **Source account / region.** Taken from the EventBridge envelope
  (`account`, `region`), falling back to `detail.awsRegion` /
  `userIdentity.accountId`. The handler refuses to tag an account that
  is not in the environment mapping.
- **Cross-account roles.** The Lambda may `AssumeRole` only into roles
  listed in `TAG_ROLE_BY_ACCOUNT` / Terraform `role_by_account`, and
  IAM only permits `sts:AssumeRole` on `cross_account_role_arns`. The
  tagger re-checks the allowlist at AssumeRole time, independent of
  the handler's early check.
- **`createdby`.** Derived from `userIdentity`: an assumed role
  resolves to the role name (e.g. `deploy-role`, not the per-session
  principal); an IAM user resolves to `userName`; other identities
  fall back to the ARN or identity type. Events with no usable caller
  identity are dropped and logged.
- **Environment.** Enforced from the configurable account mapping
  (`TAG_ENVIRONMENT_BY_ACCOUNT`, values restricted to `dev`, `qa`,
  `prod`). Unmapped accounts are dropped, not tagged.
- **Required tags.** `environment`, `managedby` (configurable,
  default `tag-compliance`), and `createdby`.
- **Preserve / conflicts.** If a required tag already exists with a
  non-empty value it is preserved, even when it differs from the
  desired value; the mismatch is logged as a `tag conflict` warning
  with existing vs desired values. Only missing tags are written.
- **Auto Scaling.** `RunInstances` calls whose `userIdentity` is an
  AWS service with `invokedBy = autoscaling.amazonaws.com` are
  skipped: those instances inherit tags from the ASG/launch template.
- **Dry-run.** `DRY_RUN` defaults to `true`: the Lambda reads existing
  tags and logs planned changes, but writes nothing. Deploy with
  dry-run, verify the logs, then set `dry_run = false` / `DRY_RUN=false`.
- **Concurrency.** At most 5 messages are processed concurrently in
  one invocation (`TAG_MAX_CONCURRENCY`, semaphore-bounded). The event
  source mapping additionally caps concurrent Lambda invocations
  (`lambda_scaling_max_concurrency`, default 10). Processing honours
  context cancellation: if the invocation context ends, unattempted
  items are reported as batch-item failures.
- **Structured logs.** `slog` JSON on stdout (CloudWatch Logs) with
  `event_id`, `kind`, `resource`, `account`, `region`, `message_id`,
  and the applied/planned tags.

## Retry semantics

| Case | Handler behaviour | SQS behaviour |
| --- | --- | --- |
| Throttling / `RequestLimitExceeded` / 5xx (`ServiceUnavailable`, etc.) | In-handler retries (default 3) with exponential backoff + jitter, then the item is reported in `BatchItemFailures` | Message is redelivered after the visibility timeout; after `maxReceiveCount` (default 5) it goes to the DLQ |
| Resource not found (`InvalidInstanceID.NotFound`, `DBInstanceNotFound`, ...) | Logged and dropped | Deleted from the queue (terminal) |
| Malformed JSON, unsupported `eventName`, missing resource IDs | Logged and dropped | Deleted (terminal) |
| Unmapped account, no allowlisted role, no caller identity | Logged and dropped | Deleted (terminal) |
| Tag conflict (existing tag differs from desired) | Logged; existing tag preserved; message handled | Deleted |
| Unknown / non-classified error | Logged; item reported in `BatchItemFailures` | Redelivered, then DLQ after `maxReceiveCount` |

Duplicate delivery is safe: tagging is idempotent (a second pass sees
the tags already present and applies nothing), and an in-process
dedup guard keyed by `eventID|kind|resource|account|region` suppresses
repeat work within one Lambda process. The in-process guard is
best-effort only — see Limitations.

## IAM and queue policies

- Lambda execution role: `sqs:ReceiveMessage/DeleteMessage/
  GetQueueAttributes/ChangeMessageVisibility` on the main queue only,
  log writes on its own log group, and
  `ec2:DescribeInstances/DescribeVolumes/CreateTags` plus
  `rds:DescribeDBInstances/ListTagsForResource/AddTagsToResource` on
  `*` (these tag APIs cannot be meaningfully scoped to individual
  resources; the blast radius is bounded by the role allowlist,
  dry-run default, and structured logging).
- Cross-account `sts:AssumeRole` is a separate policy, present only
  when `cross_account_role_arns` is non-empty.
- SQS main-queue policy allows `sqs:SendMessage` only from
  `events.amazonaws.com` with `aws:SourceArn` equal to this module's
  rule — no other principal can inject messages.
- Alarms: DLQ not empty, main-queue oldest-message age > 300s,
  Lambda errors, Lambda throttles.

## Build and deployment

Prerequisites: Go 1.27+, Terraform >= 1.5, and (for a real deployment)
a CloudTrail trail in each source account configured to send events
to EventBridge, plus a role in each source account trusting the
central account.

    # 1. Build the Lambda zip (linux/arm64, provided.al2023)
    ./scripts/build.sh
    # writes build/lambda.zip (contains "bootstrap")

    # 2. Deploy the example (replace account IDs first)
    cd terraform/examples/complete
    terraform init
    terraform plan -var own_account_id=111111111111
    terraform apply -var own_account_id=111111111111   # dry_run=true

    # 3. Verify dry-run logs show "dry-run: would apply tags",
    #    then redeploy with dry_run=false to start writing tags.

The Terraform module lives at `terraform/modules/tag-compliance` and
is reusable on its own; the example at
`terraform/examples/complete` is a concrete, single-central-account
deployment with two cross-account sources.

## Local verification (offline)

    gofmt -l .                 # no output = clean
    go vet ./...
    go test -race ./...
    terraform fmt -recursive terraform
    cd terraform/examples/complete
    terraform init -backend=false
    terraform validate

Tests use only fakes — no AWS credentials, no network calls to AWS.
Covered: fixture parsing for all three event types (including a
multi-instance `RunInstances`), assumed-role `createdby` derivation,
Auto Scaling skip, dry-run (no writes), preserve-existing/conflict,
mixed batches (one success, one throttled failure, one malformed,
one missing resource), throttling recovery via retries, concurrent
duplicate delivery (exactly one `ApplyTags` per resource), a
concurrency ceiling of 5, context cancellation, and unknown-account
handling. Fixtures live in `testdata/`.

## Limitations

- **CloudTrail wiring is out of scope.** The module only filters
  EventBridge events. If a source account/region's CloudTrail is not
  sending to EventBridge (or the rule is not in the receiving
  region/account), no events arrive. Deploy one module instance per
  receiving region/account.
- **Eventual visibility.** A create event can arrive before the
  resource is readable; the tagger then returns not-found and the
  message is dropped (terminal) instead of retried. This is a
  deliberate choice to avoid DLQ churn, but it means some very fast
  creates may be missed. If this bites in practice, switch the
  not-found path to a batch-item failure (redelivery) and rely on
  the DLQ as the safety net.
- **In-process dedup only.** The duplicate guard lives in Lambda
  process memory. Across processes/invocations, correctness rests
  on idempotent tagging (read-then-apply only missing tags), not on
  the guard.
- **Conflicts are preserved, not corrected.** An existing
  `environment` tag that disagrees with the account mapping is left
  in place and only logged. Fixing such tags requires an out-of-band
  remediation.
- **Auto Scaling detection is heuristic** (`invokedBy` /
  AWS-service identity). Instances launched by other services that
  hide the identity, or direct `RunInstances` calls that happen to
  use an `autoscaling.amazonaws.com` identity, are handled per that
  heuristic.
- **Resource-level IAM scoping is not possible** for `ec2:CreateTags`
  / `rds:AddTagsToResource` as deployed; see the IAM section.
- **No backfill.** Only events seen after deployment are tagged.
  Pre-existing untagged resources are not scanned.
- **RDS tagging needs the instance ARN**, resolved via
  `DescribeDBInstances` at apply time; a race with deletion surfaces
  as not-found and is dropped.
- The handler treats unknown errors as retryable (batch-item
  failure) rather than dropping them, which can DLQ a permanently
  broken message — intentional, so failures stay visible.

## Operational recovery

- **DLQ messages.** Inspect them first (CloudWatch alarm
  `<prefix>-tag-compliance-dlq-not-empty` fires on any visible DLQ
  message). Classify by log line: throttling storms, persistent
  not-found, or a bad mapping. Fix the root cause, then move DLQ
  messages back to the main queue (SQS console "Move" or
  `aws sqs` StartMessageMovementTask). Messages are retained for
  14 days.
- **Unmapped account / no role.** Add the account to
  `environment_by_account` and (for cross-account) to
  `role_by_account` + `cross_account_role_arns`, redeploy, then
  redrive the DLQ. Do not widen the allowlist beyond roles you
  control.
- **Tag conflicts.** Search logs for `tag conflict`. Decide whether
  the existing tag is authoritative; if not, fix the resource's
  tags directly (or change the mapping) — the Lambda will not
  overwrite them.
- **Dry-run surprises.** In dry-run, log lines say
  `dry-run: would apply tags` with the planned tag set. No writes
  occur. Use this to validate a new account mapping before enabling
  writes.
- **Queue age alarm.** Oldest-message age > 300s usually means the
  event source mapping is disabled, the Lambda is erroring, or
  throttling is saturating retries. Check Lambda errors/throttles
  alarms and the structured logs.
