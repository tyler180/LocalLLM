# AWS Multi-Account Tag Compliance Pipeline

A reference implementation of an event-driven pipeline that watches CloudTrail
for resource-creation API calls, then adds required governance tags
(`managedby`, `createdby`, `environment`) to the newly created resources —
across multiple AWS accounts, without ever overwriting tags that already exist.

```
CloudTrail (management events)
        │  RunInstances / CreateVolume / CreateDBInstance
        ▼
EventBridge rule  ── filtered by source + event name ──►  SQS queue (+ DLQ)
                                                              │
                                                              ▼
                                              Go Lambda (AWS SDK v2, provided.al2023)
                                              - resolves account + region
                                              - derives createdby from caller identity
                                              - enforces environment from account map
                                              - assumes allowlisted cross-account role
                                              - additive-only tagging, conflict reporting
                                              - ASG-managed resources skipped
                                              - dry-run by default
```

## What it does

For every supported creation event the Lambda:

1. **Resolves the source account** — `recipientAccountId` first, then the
   caller identity's account, then the ARN-embedded account, then the
   EventBridge envelope account.
2. **Resolves the region** — `awsRegion` from the event detail.
3. **Discovers the resource(s)** created by the call:
   - `RunInstances` — every instance in `instancesSet.items[]` (multi-instance
     launches are handled; each instance is tagged individually).
   - `CreateVolume` — the EBS volume id from `responseElements`.
   - `CreateDBInstance` — the RDS DB instance ARN.
4. **Derives `createdby`** from the CloudTrail caller identity, in priority
   order:
   | Caller type | `createdby` value |
   |---|---|
   | `invokedBy` present (service invocation) | `service/<invokedBy>` |
   | AssumedRole (incl. role chaining via session issuer) | `assumed-role/<RoleName>` |
   | IAMUser | `iam-user/<UserName>` |
   | root account | `root-account/<AccountId>` |
   | AWS service / service-linked role | `service/<service>` |
   | Federated | `federated/<PrincipalId>` |
   | anything else | `unknown/<type>` |

   Session names are deliberately dropped so the value is stable across
   sessions of the same role.
5. **Enforces `environment`** from the configured account → environment map
   (`dev`, `qa`, `prod`). The account must be mapped; unmapped accounts are
   skipped. The environment is never taken from the event payload.
6. **Plans additive-only tags**:
   - Missing required tags are added.
   - Existing tags with the desired value are left alone (idempotent).
   - Existing tags with a *different* value are reported as **conflicts** and
     never modified.
   - Resources carrying `aws:autoscaling:groupName` (Auto Scaling managed) are
     **skipped** — their tags are owned by the scaling group.
7. **Tags the resource**, assuming a per-account cross-account role when one
   is configured for that account (the role ARN must match the configured
   allowlist patterns, enforced in both Terraform and the Lambda).

Dry-run mode (the default) performs steps 1–6 and logs the planned tags, but
never calls any tagging API.

## Repository layout

```
cmd/lambda/            Lambda entrypoint: SQS batch handler, bounded concurrency,
                       cancellation, partial batch item failures
internal/config/       env-var-only configuration loading (no AWS calls)
internal/events/       EventBridge/CloudTrail envelope parsing, account resolution
internal/identity/     createdby derivation from caller identity
internal/tagging/      additive-only tag planning, conflict detection, ASG skip
internal/aws/          narrow Lister/Tagger interfaces over EC2/RDS SDK clients,
                       cross-account session provider with role allowlist
internal/dedup/        LRU+TTL dedup cache (injectable clock for tests)
internal/processor/    the engine: discovery → planning → tagging → reporting
modules/tag-pipeline/  reusable Terraform: queue+DLQ, EventBridge rule, Lambda,
                       ESM with ReportBatchItemFailures, least-privilege IAM, alarms
modules/tagging-role/  reusable Terraform: per-account tagging role with trust policy
examples/basic/         concrete single-account wiring of both modules
scripts/build.sh       builds dist/tag-compliance-lambda.zip (linux/arm64)
testdata/              realistic EventBridge/CloudTrail fixtures (synthetic IDs)
```

## Configuration

The Lambda reads **only environment variables** (set by Terraform):

| Variable | Meaning | Default |
|---|---|---|
| `TAG_DRY_RUN` | `true` = plan only, never tag | `true` |
| `TAG_MANAGEDBY` | value enforced for the `managedby` tag | required |
| `TAG_ACCOUNT_ENVIRONMENTS` | JSON map `accountId → dev\|qa\|prod` | required |
| `TAG_ACCOUNT_ROLES` | JSON map `accountId → role ARN` for cross-account tagging | `{}` |
| `TAG_ALLOWED_ROLE_PATTERNS` | JSON list of glob patterns role ARNs must match | `["arn:aws:iam::*:role/*"]` |
| `TAG_MAX_CONCURRENCY` | max messages processed concurrently per invocation | `5` |
| `TAG_DEDUP_TTL_SECONDS` | dedup cache entry TTL | `900` |
| `TAG_DEDUP_MAX_ENTRIES` | dedup cache size (LRU beyond) | `10000` |

No AWS credentials are read from the repo, fixtures, or Terraform state; at
runtime the Lambda uses its task role and the STS assume-role chain.

## Build, test, deploy

```sh
# Format, vet, race-enabled tests, terraform fmt/validate (all offline)
make check

# Build the deployment zip (linux/arm64 by default; ARCH=x86_64 to override)
./scripts/build.sh

# Deploy the example (requires AWS credentials in your environment; the repo
# never contains any)
cd examples/basic
terraform init
terraform plan -var audit_account_id=111111111111
terraform apply
```

Deployment order for a real multi-account rollout:

1. For each member account: apply `modules/tagging-role` **in that account**,
   trusting the pipeline account (optionally with an `external_id`).
2. In the pipeline account: apply `modules/tag-pipeline`, passing every member
   role ARN in `account_roles` and the account → environment mapping in
   `account_environments`.
3. Build and upload the Lambda zip (`scripts/build.sh`), point
   `lambda_filename` or `lambda_s3_bucket`/`lambda_s3_key` at it, and apply.
4. Review dry-run logs for a soak period, then set `dry_run = false`.

## Retry semantics

- **Malformed or unsupported messages** (unparseable JSON, wrong detail-type,
  unsupported event name, unmapped account, CloudTrail events that carry an
  `errorCode`): logged and **consumed** — they never enter the DLQ.
- **Transient failures** (SQS/Lambda throttling, 5xx from EC2/RDS, network
  errors): the message is returned as an SQS **batch item failure**
  (`ReportBatchItemFailures`), so only that message is retried after SQS
  backoff; the rest of the batch is acknowledged.
- **In-invocation retries**: discovery and tagging calls are retried with
  exponential backoff + jitter for throttling and transient errors.
- **Exhausted retries / permanent failures**: the message eventually exceeds
  `maxReceiveCount` (default 5) and is redriven to the **DLQ**.
- **Duplicates**: EventBridge/SQS is at-least-once. An LRU+TTL cache keyed by
  CloudTrail `eventID` suppresses re-processing within the TTL; per-event-ID
  serialization makes concurrent duplicate deliveries safe. Tagging is
  idempotent anyway (additive-only), so a duplicate that slips through is a
  no-op.
- **Cancellation**: the handler respects context cancellation; in-flight work
  finishes, unprocessed messages are reported as failures for redelivery.

## Operational recovery

1. **DLQ not empty** (alarm fires): inspect messages:
   ```sh
   aws sqs receive-message --queue-url <dlq_url> --max-number-of-messages 10
   ```
   Each message is the original EventBridge envelope; the structured Lambda
   logs (searchable by `event_id`) show why it failed.
2. **Fix the root cause** (permissions, missing account mapping, resource
   already deleted), then **redrive**:
   ```sh
   aws sqs start-message-move-task \
     --source-arn <dlq_arn> --destination-arn <queue_arn>
   ```
   (or copy messages back manually with `send-message`/`receive-message`).
3. **Queue aging** (oldest message > 15 min): check Lambda errors/throttles
   alarms, reserved concurrency, and downstream API quotas.
4. **Conflict reports**: search logs for `"action":"conflict"`. These are
   resources whose existing tag disagrees with policy (e.g.
   `environment=staging` where the account maps to `dev`). The pipeline never
   overwrites them — reconcile the tag or the account mapping manually.
5. **Rolled-back change**: `terraform destroy` removes only resources it
   created; tags applied to customer resources are *not* tracked by Terraform
   and must be removed manually if desired.

## Alarms

| Alarm | Fires when |
|---|---|
| `<name>-dlq-not-empty` | any message lands in the DLQ |
| `<name>-queue-old-messages` | oldest message > 15 min (3 consecutive periods) |
| `<name>-lambda-errors` | > 5 invocation errors in 5 min |
| `<name>-lambda-throttles` | any throttle in 5 min |

All accept an optional SNS topic ARN for notifications.

## Limitations

- **Discovery is eventual-consistent.** EC2/RDS describe calls may briefly not
  show the just-created resource; the pipeline retries with backoff, but a
  resource deleted before discovery is reported as missing and skipped (not
  an error).
- **In-memory dedup is per-execution-environment.** Two Lambda instances can
  both process the same event once. Tagging is idempotent, so this is a
  duplicate log line, not a duplicate tag.
- **`RunInstances` for spot/fleet requests** is covered (the API name is the
  same), but resources created by *other* APIs (e.g. `RequestSpotFleet`
  inner launches, `CreateAutoScalingGroup` instances) are out of scope by
  design — ASG-managed instances are explicitly skipped.
- **Elastic IP / EBS from AMI snapshots**: only `CreateVolume` is handled;
  volumes created implicitly (from snapshots at launch, RDS volumes) are not.
- **Tag limits**: AWS allows 50 tags per resource; the pipeline does not
  pre-check quota — `CreateTags`/`AddTagsToResource` failures surface as
  retryable/permanent errors.
- **Single-region deployment per stack.** Deploy one stack per region, or
  extend the EventBridge rule; the SQS queue and Lambda are regional.
- **No cross-partition support** (aws-cn, aws-us-gov) in the default role
  allowlist patterns; adjust `allowed_role_patterns` and ARN formats.
- **Cost**: every supported creation event costs one Lambda invocation plus a
  handful of describe/tag API calls. Event filtering happens on the EventBridge
  bus, so unrelated CloudTrail traffic never reaches the queue.

## Local development

Everything runs offline:

```sh
go test -race ./...        # unit + integration-ish tests with fakes, no AWS
go vet ./...
gofmt -l .                  # must print nothing
terraform fmt -recursive -check
(cd modules/tag-pipeline && terraform init -backend=false && terraform validate)
```

Fixtures in `testdata/` are synthetic EventBridge/CloudTrail envelopes (fake
account IDs, instance IDs, ARNs). The test suite covers: multi-instance
launches, volumes, RDS, service-invoked events, failed API calls
(`errorCode`), malformed JSON, duplicates (including concurrent delivery of
the same event ID), mixed success/failure batches, throttling recovery and
exhaustion, missing resources, cancellation, and the concurrency bound.