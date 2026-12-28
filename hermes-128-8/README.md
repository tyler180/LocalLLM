# Tag Compliance Pipeline

An AWS multi-account tag compliance enforcement pipeline. CloudTrail
management events for resource-creation APIs are routed through
EventBridge into an SQS work queue and consumed by a Go Lambda
(AWS SDK Go v2) that verifies and, unless dry-run is enabled, applies
mandatory tags:

- `environment` — derived from a configurable account-to-environment
  mapping (values restricted to `dev`, `qa`, `prod`)
- `createdby`   — derived from the CloudTrail caller identity; for
  assumed roles the session issuer's role name is preferred
- `managedby`   — required; taken from the create call's tags when
  present, otherwise a configured default

Supported create events: `ec2:RunInstances` (including multiple
instances per call), `ec2:CreateVolume`, `rds:CreateDBInstance`.

Everything in this repository builds, tests, and validates **fully
offline**. No AWS credentials are read, no live AWS API is contacted,
and nothing is deployed by any script here.

## Architecture

```
CloudTrail (management events, all accounts -> home account)
   |
   v
EventBridge rule (filters: aws.ec2/aws.rds, eventName in
   |              RunInstances/CreateVolume/CreateDBInstance)
   v
SQS work queue  <-- redrive policy -->  DLQ (poison messages)
   |
   v (event source mapping, ReportBatchItemFailures,
   |  scaling_config.maximum_concurrency = 5)
Lambda (Go, provided.al2023, tag-enforcer binary)
   |
   +-- home account:    direct EC2/RDS describe+tag calls
   +-- member accounts: sts:AssumeRole -> allowlisted
   |                    TagEnforcerRole (segment-wise wildcard
   |                    allowlist, e.g. arn:aws:iam::222*:role/TagEnforcer*)
   v
Structured JSON logs (stdout) -> CloudWatch Logs
```

Terraform modules (all under `terraform/modules/`):

| Module              | Contents |
|---------------------|----------|
| `queue`             | SQS queue + DLQ, redrive policy, queue policy (EventBridge produce, optional cross-account Lambda consume) |
| `event-rule`        | EventBridge rule with event pattern + SQS target and retry policy |
| `lambda`            | Function, least-privilege execution role, ESM with partial batch failure reporting, reserved concurrency |
| `alarms`            | DLQ depth, Lambda errors/throttles, queue iterator-age alarms |
| `cross-account-role`| Member-account `TagEnforcerRole` with home-account trust and optional external id |

A concrete wiring example lives in `terraform/environments/example/`.

## Enforcement semantics

- **Dry-run by default.** `dryRun = true` (the default) logs what would
  change without calling any mutating API. Flip to `false` only after a
  soak period reviewing `DRY-RUN` log lines.
- **Preserve existing valid tags.** The enforcer only *adds* missing
  enforced keys. An existing tag with a valid value that conflicts with
  policy (e.g. `environment=prod` on an account mapped to `dev`) is
  preserved and reported as a violation, never overwritten. An existing
  tag with an *invalid* value (empty/whitespace, or a non-allowed
  environment) is overwritten.
- **Auto Scaling-managed instances are skipped.** RunInstances events
  carrying an `aws:autoscaling:groupName` tag (or an ASG service role
  caller) are logged and acknowledged without tagging.
- **Source account and region** are resolved from the EventBridge
  envelope, falling back to the CloudTrail detail; both are required and
  validated.
- **Cross-account targeting** only proceeds when the source account
  differs from the home account *and* the derived role ARN matches the
  configured allowlist. Otherwise the event is reported as a violation
  (not retried).
- **createdby derivation**: for `AssumedRole` identities the session
  issuer role name wins (`role:DeployRole`); otherwise the IAM user name
  (`user:alice`). This survives session-name churn.

## Retry semantics

| Situation | Outcome | Retried? |
|-----------|---------|----------|
| Malformed/unparseable message, unsupported event | `malformed` | No — acknowledged and dropped (poison-message protection) |
| Create call that failed in CloudTrail (`errorCode` set) | `noop` | No |
| Resource already deleted before processing (NotFound) | `noop` | No |
| ASG-managed instance | `skipped` | No |
| Duplicate delivery (same `eventID` within dedup TTL, default 10m) | `duplicate` | No |
| Throttling / transient AWS error | in-process retry (bounded delays) then `failed` | Yes — reported as SQS batch item failure, redelivered |
| Unmapped account, disallowed cross-account role | `violation` | No — configuration must be fixed |
| Cancellation / invocation deadline | `failed` (retryable) | Yes |

Batch behavior: the ESM is configured with
`function_response_types = ["ReportBatchItemFailures"]`, so a batch with
mixed success and failure only redelivers the failed receipts; successful
messages are deleted by the ESM. Malformed messages are deliberately
*not* reported as item failures — retrying them can never succeed and
they would otherwise burn the redrive budget.

Concurrency is bounded twice: in-process semaphore (max 5 handlers,
`maxConcurrency`, capped at 5 by validation) and
`scaling_config.maximum_concurrency` / `reserved_concurrent_executions`
on the Lambda (default 5). Cancellation of the Lambda invocation
context aborts in-flight work; unfinished messages surface as retryable
failures.

## Configuration

Config is read from `TAG_ENFORCER_CONFIG` (JSON) or individual
`TAG_ENFORCER_*` environment variables:

| Variable | JSON field | Default |
|----------|-----------|---------|
| `TAG_ENFORCER_DRY_RUN` | `dryRun` | `true` |
| `TAG_ENFORCER_MAX_CONCURRENCY` | `maxConcurrency` | `5` (hard cap) |
| `TAG_ENFORCER_HOME_ACCOUNT` | `homeAccountID` | `""` |
| `TAG_ENFORCER_ENVIRONMENT_MAP` | `environmentByAccount` | `{}` (`111...,dev,222...,prod` in env form) |
| `TAG_ENFORCER_ALLOWED_ROLES` | `allowedCrossAccountRoles` | `[]` (comma-separated, `*` wildcards per ARN segment) |
| `TAG_ENFORCER_DEFAULT_MANAGED_BY` | `defaultManagedBy` | `""` |
| `TAG_ENFORCER_DEDUP_TTL` (JSON only) | `dedupTTL` | `10m` |
| `TAG_ENFORCER_INVOCATION_TIMEOUT_SECONDS` | — (handler only) | `240` |

Invalid configuration fails fast at startup (Lambda exits non-zero),
which CloudWatch/alarms will surface rather than silently misbehaving.

## Build, test, validate (all offline)

```sh
gofmt -l .                 # must print nothing
go vet ./...
go test -race ./...
terraform fmt -recursive   # under terraform/
cd terraform/environments/example && terraform init -backend=false && terraform validate
```

Packaging for deployment (cross-compiles; does not deploy anything):

```sh
make package               # build/tag-enforcer.zip containing bootstrap
```

The zip is uploaded to S3 and referenced by the `lambda` module
(`package_bucket` / `package_key`). Deployment itself is deliberately
out of scope — wire `terraform apply` (or your CD pipeline) to the
example environment when you are ready, with real credentials in *your*
environment, never in this repo.

## Operational recovery

**Messages stuck in the DLQ.** Each DLQ message is one event that
exhausted `maxReceiveCount` (default 5) deliveries. Inspect via
CloudWatch Logs using the `eventID` logged with every failure. Common
causes: repeated throttling (raise the ESM batch window or reduce
concurrency), a missing/renamed cross-account role (fix the allowlist or
the member role), a bad config (fix `TAG_ENFORCER_CONFIG`, redeploy).
Redrive after fixing:

```sh
aws sqs start-message-move-task \
  --source-arn <queue-arn> --destination-arn <dlq-arn> \
  --max-message-count 100   # or drain fully; then verify queue depth
```

**False-positive violations (wrong environment mapping).** Update
`environmentByAccount`, redeploy. Violation events are acknowledged
(not retried), so reprocessing requires re-driving the events — e.g. by
replaying from the DLQ or re-running the CloudTrail lookup for the
affected `eventID`s.

**Enforcer deployed but tagging nothing.** Check `dryRun` (default
true — by design), then CloudWatch Logs for `DRY-RUN` lines showing what
*would* be applied.

**Poison message blocking nothing.** By design: malformed messages are
dropped, not redriven. The DLQ alarm fires only on genuine processing
failures.

**Rollback.** The Lambda is stateless; roll back by redeploying the
previous S3 package version (the module supports pinning
`package_version_id`). No data migration is ever required — the only
mutating action is adding tags, which is additive and idempotent.

## Limitations

- **Create-time coverage only.** The pipeline reacts to create events;
  it does not continuously audit or remediate drift on existing
  resources. Pair with AWS Config rules / Tag Policies for that.
- **EventBridge at-least-once, not exactly-once.** Duplicates are
  suppressed by an in-memory dedup cache (per Lambda container, 10m
  TTL). Two *different* containers can both process the same event;
  tag application is idempotent so the worst case is a duplicate log
  line, not a duplicate tag.
- **Dedup is per-container.** It does not survive container recycling
  and is not shared across accounts/regions.
- **Delivery-side loss is possible.** If EventBridge fails to deliver to
  SQS after its retry policy, the event is gone (no DLQ for the
  delivery path). CloudTrail-to-EventBridge is the system of record for
  reconstruction.
- **EC2 IAM scoping.** `ec2:CreateTags`/`Describe*` do not support
  resource-level permissions, so those statements use `*` resources;
  the effective scope is the account boundary plus the cross-account
  role trust policy.
- **RDS tags via `ListTagsForResource`/`AddTagsToResource`** require the
  DB to exist; a create event processed before the resource is visible
  results in a NotFound no-op rather than a retry (the resource
  creation itself already succeeded).
- **Single-region Lambda.** The enforcer reads the region from the
  event and builds region-scoped clients, but the Lambda itself is
  deployed per-region; a global rollout needs one stack per region
  sharing the allowlist and mapping.
- **No encryption key management** is configured for SQS/Logs in the
  example; add KMS CMKs if your compliance baseline requires it.

## Repository layout

```
cmd/tag-enforcer/        Lambda entrypoint (SQS event handler)
internal/config/         Config loading + validation (fail-safe defaults)
internal/events/         EventBridge/CloudTrail parsing (fixtures in testdata/)
internal/tags/           Tag policy engine (plan: add/preserve/conflict)
internal/resolve/        Account/region resolution, role ARN allowlist
internal/awsapi/         Narrow AWS interfaces + in-memory fakes (offline tests)
internal/pipeline/       Batch processing, dedup, bounded concurrency, retries
internal/tagger/         Real AWS SDK v2 clients (EC2, RDS, STS)
internal/logging/        Structured JSON logging (slog)
terraform/modules/       queue, event-rule, lambda, alarms, cross-account-role
terraform/environments/example/  Concrete wiring example
testdata/                Realistic CloudTrail event fixtures
```