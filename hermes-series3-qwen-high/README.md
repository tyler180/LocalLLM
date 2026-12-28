# Multi-Account Tag Compliance Pipeline

A working infrastructure-engineering reference: AWS **CloudTrail API events** flow
through **EventBridge → SQS** into a **Go AWS Lambda (AWS SDK v2)** that enforces
required tags on freshly created resources across multiple accounts, with all
infrastructure defined as reusable **Terraform**.

Enforced tag contract on every created EC2 instance, EBS volume and RDS DB
instance:

| Tag           | Value source                                              |
|---------------|-----------------------------------------------------------|
| `environment` | Configurable account → `dev`/`qa`/`prod` mapping          |
| `managedby`   | Static configured value (default `platform-team`)         |
| `createdby`   | Caller identity derived from CloudTrail, including the session issuer of assumed roles |

## Architecture

```
                ┌──────────── member accounts (prod, dev, ...) ────────────┐
                │  CloudTrail ──> EventBridge default bus                  │
                └───────────────────────────┬──────────────────────────────┘
                                            │ rule: source=aws.ec2|aws.rds,
                                            │ detail-type="AWS API Call via
                                            │ CloudTrail", eventName in
                                            │ {RunInstances, CreateVolume,
                                            │  CreateDBInstance}
                                            ▼
                          SQS main queue  (redrive ──> DLQ after 5 receives)
                                            │
                                            ▼  Event Source Mapping
                          ┌──────────────────────────────────────┐
                          │ Lambda (Go, SDK v2, arm64)            │
                          │  - parse + validate event             │
                          │  - resolve account/region             │
                          │  - skip ASG-managed + failed calls    │
                          │  - describe existing tags             │
                          │  - diff vs desired (never overwrite)  │
                          │  - assume allowlisted role cross-acct │
                          │  - CreateTags / AddTagsToResource     │
                          │  - ReportBatchItemFailures            │
                          └──────────────────────────────────────┘
```

Terraform layout:

```
terraform/
  modules/
    tag-pipeline/     queue+DLQ+rule+Lambda+ESM+IAM+alarms (reusable)
    member-role/      least-privilege tagging role for a member account
  example/            concrete 3-account wiring (111/222/333 placeholder IDs)
```

## Repository layout

```
cmd/tag-compliance-lambda/   Lambda entrypoint (partial batch failures)
internal/config/             env-var config, validation, dry-run default
internal/events/             CloudTrail/EventBridge parsing, caller derivation
internal/tags/               desired-tag computation + diff (preserve/conflict)
internal/pipeline/           batch processing, concurrency, retries, skips
internal/awsclient/          SDK v2 clients + narrow interfaces for tests
internal/logx/               structured JSON logging (log/slog)
testdata/fixtures/           realistic offline event fixtures
build/build.sh               cross-compiles + zips the Lambda
terraform/                   modules + example (see above)
```

## Event handling rules

- **RunInstances** (including multi-instance): every `instanceId` in
  `responseElements.instancesSet.items` is tagged.
- **CreateVolume**: tags `responseElements.volumeId`.
- **CreateDBInstance**: tags `responseElements.dBInstance.dBInstanceIdentifier`.
- **Account/region resolution**: account from `userIdentity.accountId`
  (fallback: ARN parsing); region from `awsRegion` (fallback: envelope region).
  Unresolvable → malformed, message fails.
- **createdby derivation**: for `AssumedRole` callers the *session issuer* ARN
  is used (the role, not the session), so `createdby` is stable across
  sessions of the same role; for IAM users the user ARN is used.
- **Cross-account**: the event account must appear in
  `CROSS_ACCOUNT_ROLES_JSON`; the Lambda assumes that exact role ARN via STS
  (allowlist enforced in config validation, IAM policy and the factory).
  Events from accounts in neither the role map nor `OWN_ACCOUNT_ID` fail the
  message (they never reach AWS writes).
- **Auto Scaling**: instances whose request carried an
  `aws:autoscaling:groupName` tag are skipped before any AWS call — the ASG
  owns their lifecycle and tags.
- **Failed API calls** (CloudTrail `errorCode`): skipped, not failed — nothing
  was created.
- **Existing tags are preserved.** The pipeline only *adds* missing keys. An
  existing key with a different value is logged as a `tag conflict detected`
  warning with existing/desired values and left untouched. Conflicts do not
  fail the message.
- **Missing resources** (already deleted before the event is processed):
  logged and skipped; the rest of the batch still succeeds.
- **Dry-run by default** (`DRY_RUN=true`): plans are logged, no write APIs are
  called. Flip to `false` only after review.

## Retry and delivery semantics

- The Lambda uses an SQS event source mapping with
  `FunctionResponseTypes = ["ReportBatchItemFailures"]`: only messages whose
  processing errored are returned as `batchItemFailures` and redelivered;
  successful messages in the same batch are deleted immediately.
- Malformed messages (bad JSON, unsupported event/source, unresolvable
  account/region, unmapped account) fail and are redelivered until
  `maxReceiveCount` (default 5), then move to the DLQ. They will never
  succeed on retry — the DLQ is their terminal state; see Recovery below.
- Transient AWS throttling is retried *in-function* with exponential backoff
  and full jitter (`MAX_RETRIES` attempts, `RETRY_BASE_DELAY_MS` base, 10 s
  cap). Exhausted retries fail the message for SQS-level redelivery.
- SQS redelivery is at-least-once: a message may be processed more than once
  (duplicate delivery, crash after tagging before ack). Tagging is
  idempotent by design — the diff step produces an empty plan for already
  compliant resources, so reprocessing is a no-op. Concurrent duplicate
  delivery is covered by tests.
- Queue settings keep redelivery safe: visibility timeout (720 s default) is
  ≥ 6× the Lambda timeout (120 s), and the DLQ retains messages for 14 days.

## Concurrency and cancellation

- In-function worker pool bounded by a semaphore; `New()` clamps the
  configured value to **[1, 5]** regardless of `MAX_CONCURRENCY`, so a single
  batch never runs more than five concurrent message processors.
- Terraform additionally sets `reserved_concurrent_executions = 5` on the
  function, bounding account-wide Lambda concurrency.
- On context cancellation (Lambda shutdown/timeout), in-flight messages
  observe it through their AWS calls, and messages not yet started are marked
  failed with `context.Canceled` so SQS redelivers them.

## Configuration (Lambda environment)

| Variable                    | Default          | Meaning                                          |
|-----------------------------|------------------|--------------------------------------------------|
| `ACCOUNT_ENVIRONMENTS_JSON` | — (required)     | `{"<acct>":"dev\|qa\|prod", ...}`               |
| `CROSS_ACCOUNT_ROLES_JSON`  | `{}`             | `{"<acct>":"arn:aws:iam::<acct>:role/..."}`     |
| `OWN_ACCOUNT_ID`            | `""`             | Pipeline account; uses base credentials         |
| `MANAGED_BY`                | `platform-team`  | Enforced `managedby` value                      |
| `DRY_RUN`                   | `true`           | Log plans instead of writing tags               |
| `MAX_CONCURRENCY`           | `5`              | Clamped to 1–5 inside the pipeline              |
| `MAX_RETRIES`               | `4`              | Throttle retry attempts                         |
| `RETRY_BASE_DELAY_MS`       | `200`            | Backoff base                                    |
| `LOG_LEVEL`                 | `info`           | `debug\|info\|warn\|error` (structured JSON)    |

Validation is strict: non-12-digit account IDs, environment values outside
dev/qa/prod, role ARNs not belonging to their account, and bad numbers all
fail at init (the function refuses to start with a broken policy).

## Build, test, deploy

Local checks (all run in CI-style fashion, no AWS access):

```sh
gofmt -l .                 # formatting
go vet ./...               # static analysis
go test -race ./...        # unit tests incl. concurrency scenarios
terraform fmt -recursive   # Terraform formatting
cd terraform/example && terraform init -backend=false && terraform validate
./build/build.sh           # produces build/tag-compliance-lambda.zip
```

Deployment (requires credentials; not performed by this repo's tooling):

```sh
./build/build.sh
cd terraform/example
terraform init            # with a real backend
terraform plan  -var-file=prod.tfvars
terraform apply
```

Member accounts: apply `terraform/modules/member-role` per member account
(assuming into it), then feed the resulting role ARNs into
`cross_account_role_arns` of the pipeline stack.

## Operational recovery

1. **DLQ alarm fires** (`tag-compliance-dlq-not-empty`): inspect messages:
   ```sh
   aws sqs receive-message --queue-url $(terraform output -raw dlq_url) \
     --max-number-of-messages 10 --visibility-timeout 60
   ```
   - *Malformed / unmapped account*: fix the producer or the
     `ACCOUNT_ENVIRONMENTS_JSON` mapping, then redrive:
     ```sh
     aws sqs start-message-move-task --source-arn <dlq-arn> \
       --destination-arn <main-queue-arn> --max-message-count 100
     ```
   - *Throttle exhaustion / transient AWS error*: redrive directly; the
     in-function backoff usually clears it.
2. **Tag conflicts** (visible as `tag conflict detected` warnings in
   CloudWatch Logs): decide per key whether the existing value is wrong
   (fix the resource manually — the pipeline never overwrites) or the mapping
   is wrong (fix `ACCOUNT_ENVIRONMENTS_JSON`).
3. **Backlog** (`queue-age` alarm): check the Lambda error/throttle alarms,
   reserved-concurrency saturation, and STS `AssumeRole` latency for member
   accounts; scale by raising `reserved_concurrent_executions` and
   `MAX_CONCURRENCY` together (in-function bound stays ≤ 5 per batch).
4. **Bad deploy**: roll back with the previous `source_code_hash` version or
   redeploy the last known-good zip; the queue buffers events during the
   outage (4-day retention).
5. **Dry-run review**: with `DRY_RUN=true`, grep logs for
   `dry-run: would add tags` to audit planned changes before flipping the
   flag off.

## Limitations

- **Regional scope**: one stack per region (the Lambda builds region-scoped
  clients from the event's `awsRegion`; deploy the stack in each region that
  emits events, or accept that out-of-region events are processed with the
  stack region's endpoints where the API allows).
- **Create-time enforcement only**: the pipeline reacts to creation events.
  Pre-existing untagged resources are not backfilled — run a separate scan
  for that (out of scope here).
- **Conflicts are report-only** by design (audit-safety over automation);
  resolving them is a manual decision.
- **EventBridge → SQS delivery is at-least-once** and EventBridge does not
  retry SQS target failures after the queue accepts the message; durability
  lives in the queue, not the rule.
- **ASG detection** relies on the `aws:autoscaling:groupName` tag present in
  the RunInstances request; instances launched by an ASG *without* that tag
  in the request (rare, e.g. custom launch templates that strip tags) would
  be tagged by the pipeline.
- **STS credential caching** is per-invocation and unencrypted in memory;
  acceptable for a short-lived Lambda, not for long-running workers.
- No org-wide OrganizationTrail/central-account configuration is created by
  the Terraform — wire CloudTrail delivery into the EventBridge bus per your
  org strategy (`event_source_accounts` gates queue ingress).
- Tests are fully offline (fakes + fixtures); no integration test against
  live AWS is included, per the project constraint of never touching live
  APIs.

## Test coverage highlights

- `internal/events`: all fixture event types, assumed-role `createdby`
  derivation, multi-instance parsing, ASG detection, API-error skip,
  malformed inputs (truncated JSON, missing detail, wrong source, missing
  account/region).
- `internal/tags`: add-missing, preserve-matching, conflict-reported-not-
  overwritten, unrelated-tag preservation, idempotency (second diff empty).
- `internal/pipeline`: end-to-end single/multi-instance tagging, dry-run
  makes no writes, volume + RDS flows, ASG skip before any AWS call, missing
  resource non-fatal, conflict non-fatal + not overwritten, throttle
  retry-then-succeed and retry-exhaustion, mixed batch (good + malformed +
  unmapped account) with exact partial-failure IDs, **concurrent duplicate
  delivery** (4 goroutines × 10 duplicates, race-clean and idempotent),
  cancellation fails unprocessed messages, concurrency clamp and observed
  peak ≤ 5 under a 20-message batch.
- `internal/awsclient`: throttle classification (SDK error codes + wrapped
  messages), tag conversion helpers.
- `internal/config`: defaults, dry-run opt-out, role allowlist, eight
  invalid-config rejections.