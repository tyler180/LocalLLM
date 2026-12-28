# AWS Multi-Account Tag Compliance Pipeline

A working infrastructure-engineering benchmark project: CloudTrail API events
delivered through EventBridge to SQS, consumed by a Go Lambda (AWS SDK v2)
that enforces mandatory resource tags across accounts.

Everything here was built and tested **locally only**: no AWS credentials were
read, no live AWS APIs were contacted, nothing was deployed. Terraform is
validated with `terraform init -backend=false` + `terraform validate`
(provider schema only, no AWS calls).

## Architecture

```
                +---------------------------+
 CloudTrail  -> | EventBridge default bus  |   filter: source aws.ec2/aws.rds,
 (org trail /  |  "AWS API Call via        |   detail-type "AWS API Call via
  per-account  |   CloudTrail"             |   CloudTrail", eventName in
  trails)      +------------+--------------|   [RunInstances, CreateVolume,
                            |               |    CreateDBInstance]
                            v               +---------------------+
                     +--------------+                       |
                     | SQS main     |<----------------------+
                     | queue + DLQ  |  redrive: maxReceiveCount -> DLQ
                     +------+-------+
                            | event source mapping
                            | PartialBatchItemFailures, batch 10,
                            | max concurrency 5
                            v
                  +------------------------+
                  | Go Lambda (SDK v2)    |  provided.al2023, arm64
                  |  parse -> policy ->  |
                  |  dry-run gate ->     |
                  |  tag EC2/RDS          |
                  +---+---------------+---+
                      |               |
        home account  |               | foreign accounts (allowlisted)
                      v               v
              ec2:CreateTags   sts:AssumeRole(tag-compliance-role,
              rds:AddTags...    ExternalId) -> then tag in-region
```

### Components

- `cmd/lambda` — Lambda entrypoint. Builds policy config from env vars, wires
  the processor, and implements `handleBatch` with **partial batch failure**
  reporting: only retryable failures are returned to SQS as
  `BatchItemFailures`; everything else is acked.
- `internal/events` — parses the EventBridge envelope + CloudTrail detail.
  Handles `RunInstances` (including multi-instance launches via
  `responseElements.instancesSet.items`), `CreateVolume`, and
  `CreateDBInstance`. Malformed input yields permanent `MalformedError`;
  non-governed events (other detail-types, other event names) are ignored.
- `internal/identity` — derives `createdby` from `userIdentity`, including
  assumed roles (`assumed-role/<Role>/<Session>` from the STS ARN) and role
  chaining (the effective session ARN is what actually made the call).
- `internal/policy` — configurable account->environment mapping restricted to
  dev/qa/prod, mandatory tags (`managedby`, `createdby`, `environment`),
  cross-account role allowlist + template + external ID, validation at
  startup.
- `internal/tagger` — `Tagger`/`Factory` interfaces plus the SDK v2
  implementation: EC2 `DescribeInstances`/`DescribeVolumes`/`CreateTags`,
  RDS `ListTagsForResource`/`AddTagsToResource`, cached STS
  assume-role sessions per (account, region), not-found vs throttle error
  mapping.
- `internal/pipeline` — the processor: dedupe, environment resolution, ASG
  skipping, tag merge/conflict logic, dry-run gate, bounded concurrency
  (semaphore, default 5), cancellation support, structured `slog` JSON logs.
- `internal/errs` — error taxonomy and classifier driving retry semantics.
- `internal/taggertest` — in-memory fake Tagger/Factory (concurrency tracking,
  injected throttles/not-found) used by all offline tests.
- `infra/modules/tag-compliance-pipeline` — reusable Terraform module.
- `infra/examples/basic` — concrete three-account example.

### Tag policy

Mandatory tags on every governed resource:

| Tag         | Value                                                      |
|-------------|------------------------------------------------------------|
| `managedby` | configured org value (e.g. `platform-team`)               |
| `createdby` | derived caller identity (see below)                       |
| `environment` | resolved from the account->environment mapping          |

`createdby` derivation:

- Assumed role (direct or chained): `assumed-role/<RoleName>/<SessionName>`
- IAM user: `iam-user/<userName>` (paths preserved)
- Bare role session: `role/<RoleName>`
- Service principal: `service/<type>` (such events are skipped as ASG-managed)

Merge semantics: existing tags are **preserved**; only missing mandatory keys
are added. An existing mandatory tag with a *different* value is a **conflict**:
it is reported in structured logs and in the batch result, never overwritten
(overwriting could destroy deliberate ownership tags from other systems).

### Event handling rules

- **Multi-instance RunInstances**: every `instanceId` in
  `responseElements.instancesSet.items` is tagged; partial failure on one
  instance does not lose the others (each write is independent and
  idempotent).
- **Source account/region**: taken from the envelope `account`/`region` with
  fallback to `detail.userIdentity.accountId` / `detail.awsRegion`. Foreign
  accounts are tagged by assuming the allowlisted role *in that account, in
  the event's region*.
- **ASG-managed instances are skipped**: event-level detection (AutoScaling
  caller identity) plus the authoritative write-time check for the
  `aws:autoscaling:groupName` tag. The ASG owns those tags.
- **Dry-run is the default** (`TAG_DRY_RUN` unset/true): intended writes are
  logged, nothing is sent to AWS. Flip to `false` only after reviewing logs.
- **Duplicates**: at-least-once delivery is handled two ways — tag writes are
  idempotent, and an in-process event-ID dedupe map acks repeats. The dedupe
  claim is *released* on retryable failure/cancellation so redelivery
  reprocesses instead of being wrongly acked.
- **Missing resources** (e.g. volume deleted immediately after creation):
  skipped as success, never retried.
- **Malformed messages**: logged as errors and acked (dropped). They will
  never succeed on retry; if you need a paper trail, alert on the
  `malformed message dropped` log pattern rather than retrying.
- **Throttling / transient faults**: classified retryable; the message is
  returned as a batch item failure and redelivered by SQS.
- **Concurrency**: in-process semaphore (default 5) bounds simultaneous tag
  writes; Terraform additionally sets Lambda reserved concurrency and ESM
  `maximum_concurrency` to the same value.
- **Cancellation**: slot acquisition and batch loops honor `ctx.Done()`;
  on cancellation the handler fails remaining records so the batch is
  redelivered on the next invocation.

### Retry semantics (documented contract)

1. SDK-level retries happen inside the AWS SDK before we see an error.
2. `errs.Classify` buckets the error: permanent (malformed, policy,
   not-found) vs retryable (throttle codes, unknown API codes, wrapped
   transients).
3. Permanent -> logged, acked, message deleted from the queue.
4. Retryable -> returned as `BatchItemFailures` entry; SQS redelivers after
   the visibility timeout (300s). Other messages in the batch are not
   redelivered (PartialBatchItemFailures).
5. After `max_receive_count` (default 5) failed receives, the message
   redrives to the DLQ (14-day retention).
6. EventBridge-level delivery to SQS has its own retry policy (3 attempts,
   1h max age) with the DLQ as dead-letter target.

## Build, test, deploy

Local (no AWS contact):

```sh
make fmt vet test     # gofmt, go vet ./..., go test -race ./...
make build            # scripts/build.sh -> build/tag-compliance-lambda.zip (linux/arm64)
make tf-validate      # terraform fmt -recursive + init -backend=false + validate
```

Deployment (not performed here; requires real AWS access):

1. `make build`
2. `cd infra/examples/basic && terraform init && terraform apply` — starts in
   dry-run mode.
3. In each member account, create `tag-compliance-role` trusting the printed
   `lambda_role_arn` with the configured external ID, granting only
   `ec2:CreateTags`, `ec2:DescribeInstances/Volumes/Tags`,
   `rds:AddTagsToResource`, `rds:ListTagsForResource`,
   `rds:DescribeDBInstances`.
4. Ensure an CloudTrail (org or per-account) trail delivers API events to the
   EventBridge default bus in the pipeline region.
5. Watch `/aws lambda/tagcompliance` logs for `dry-run: would apply tags`
   entries; when satisfied, set `dry_run = false` and apply.

## Operational recovery (runbook)

- **DLQ not empty** (alarm fires): pull a message, find `event_id` in the
  structured logs, classify: malformed/policy events are expected drops
  (fix the producer or the account mapping); throttle-driven exhaustion means
  sustained API limits — raise `max_concurrency` cautiously or widen
  `max_receive_count`, then redrive. Redrive via
  `aws sqs start-message-move-task --source-arn <dlq> --destination-arn <main>`
  (console: "Monitor -> Actions -> Start DL redrive" on the DLQ).
- **Stuck backlog** (queue-age alarm): check Lambda throttles/errors, ESM
  state (`aws lambda list-event-source-mappings`), and whether the execution
  role lost `sqs:ReceiveMessage` or an assume-role trust changed.
- **Cross-account tagging suddenly failing**: verify the member role trust
  still names the Lambda role and the external ID matches; a rotated external
  ID without a coordinated role update breaks all foreign-account tagging
  while home-account tagging keeps working (a classic silent partial outage —
  the DLQ/error alarms are your signal).
- **Bad tag policy pushed**: set `dry_run = true` and apply first; the
  pipeline never deletes or overwrites tags, so a bad rollout is recoverable
  by simply stopping writes.
- **Poison message that must be dropped**: delete it from the DLQ manually
  after logging the event ID; the pipeline treats malformed input as
  non-retryable by design.

## Limitations

- Dedupe is per Lambda container lifetime (in-memory map, 1h TTL pruning);
  cross-container duplicates rely on tag-write idempotency, which is safe
  because writes are merge-only.
- Conflict reporting is log/result-level only; there is no external ticketing
  integration. Existing conflicting tags are preserved, never fixed
  automatically — that is a deliberate policy choice, not an oversight.
- ASG detection uses event identity plus the `aws:autoscaling:groupName` tag
  at write time. An ASG launch whose tags propagate *after* our write could
  still receive our tags briefly; the ASG's own propagation then wins.
- Only the default EventBridge bus and one pipeline region per deployment.
  Multi-region means one stack per region (the module is reusable for this).
- The Lambda tags resources but does not remediate pre-existing untagged
  resources; that requires a separate inventory sweep.
- `provided.al2023` + arm64 only; the build script targets that pair.
- Terraform validation here is provider-schema-only (`-backend=false`,
  `validate`); no plan/apply was run against real AWS.

## Repository layout

```
cmd/lambda/                 Lambda entrypoint + handler tests
internal/errs/              error taxonomy + classifier
internal/events/            EventBridge/CloudTrail parsing
internal/identity/          createdby derivation
internal/policy/            policy config + validation
internal/pipeline/          processor (dedupe, conflicts, dry-run, concurrency)
internal/tagger/            Tagger interface + SDK v2 implementation
internal/taggertest/        offline test doubles
testdata/                   realistic event fixtures
infra/modules/...           reusable Terraform module
infra/examples/basic/       concrete example stack
scripts/build.sh            Lambda zip packaging
```
