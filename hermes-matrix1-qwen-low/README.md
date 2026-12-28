# AWS Multi-Account Tag Compliance Pipeline

CloudTrail API events (EC2 `RunInstances`, EBS `CreateVolume`, RDS
`CreateDBInstance`) flow through EventBridge into SQS, where a Go Lambda
(AWS SDK v2) enforces a tag policy across accounts: it derives the caller
identity, maps the source account to an environment, applies missing
required tags (`managedby`, `createdby`, `environment`) through
allowlisted cross-account roles, preserves existing valid tags, reports
conflicts, skips Auto Scaling-managed resources, and dead-letters poison
messages.

Everything here is runnable offline: `make test` never contacts AWS.

## Architecture

```
CloudTrail (all regions, org trail)
        |
        v
EventBridge default bus  --(rule: source aws.ec2/aws.rds,
        |                  eventName RunInstances/CreateVolume/CreateDBInstance)
        v
SQS pipeline queue  <-- redrive policy -->  DLQ (14-day retention)
        |  event source mapping
        |  ReportBatchItemFailures, batch <= 10
        v
Lambda (Go, provided.al2023, arm64, reserved concurrency = 5)
        |
        |  per record:
        |  1. parse EventBridge envelope + CloudTrail detail
        |  2. dedup by eventID (in-memory, TTL-bounded)
        |  3. classify event -> resource targets
        |     (RunInstances fans out to every instance id)
        |  4. resolve account/region/caller, detect ASG-managed
        |  5. build tag plan: add missing, preserve existing,
        |     report conflicts, skip ASG/unmapped accounts
        |  6. apply via STS AssumeRole (allowlisted) ->
        |     ec2:CreateTags / rds:AddTagsToResource
        v
CloudWatch Logs (JSON) + alarms (DLQ depth, errors, age, throttles)
```

Packages:

- `cmd/tag-compliance` — Lambda entrypoint; converts SQS events to the
  internal record shape and maps results to `batchItemFailures`.
- `internal/pipeline` — batch orchestration: concurrency (bounded at 5),
  cancellation, dedup, DLQ moves, partial-failure classification.
- `internal/policy` — pure tag-plan evaluation (no I/O; heavily tested).
- `internal/resolver` — account/region/caller derivation from CloudTrail
  identity, including assumed-role chains; ASG detection via the
  `aws:autoscaling:groupName` tag.
- `internal/applier` — tagging port. `LiveApplier` does STS assume-role +
  EC2/RDS tagging and classifies throttle vs permanent errors;
  `Recorder` is the offline test double.
- `internal/dedup` — duplicate-delivery collapse: the first delivery owns
  the event, concurrent duplicates wait and report `duplicate`, failed
  events are released for redelivery.
- `internal/config` — env-driven configuration with injection-friendly
  `getenv` (tests run offline).
- `internal/lambdasqs` — SQS event / `batchItemFailures` wire types.

## Retry semantics

| Situation | Behavior |
|---|---|
| Malformed JSON / unparseable envelope | Permanent: moved to DLQ immediately (if a DLQ mover is configured); otherwise reported as item failure so SQS redrive dead-letters it after `maxReceiveCount`. |
| Throttling from AWS tagging APIs (`Throttling*`, `RequestLimitExceeded`, `SlowDown`, 429/503) | Retryable: not reported as applied; SQS visibility timeout expires and the message is redelivered. The dedup key is released so redelivery re-processes it. |
| Other AWS API errors (AccessDenied, InvalidID, ...) | Permanent: reported as item failure, message drains via redrive to the DLQ after repeated failures. Inspect logs for `item_failed`. |
| Resource missing from the event (e.g. no `instanceId` in response) | Permanent failure for that record; other records in the batch still succeed (partial batch failure reporting). |
| Duplicate delivery (same `eventID`) | While the first delivery is in flight, duplicates wait and return success without re-tagging. After success, duplicates are no-ops until the dedup TTL reclaims the key. |
| Lambda cancellation/timeout | Unprocessed records are returned as item failures (retryable); in-flight tagging calls observe context cancellation and fail retryably. |
| EventBridge -> SQS delivery failures | The EventBridge target has its own retry policy and DLQ config in the module. |

Message flows are at-least-once; tagging is idempotent (same tags
re-applied are no-ops at the API level) and dedup collapses warm-container
duplicates.

## Configuration (Lambda env vars)

All provided by the Terraform module:

- `TAG_ACCOUNT_ENV` — `acct=env,...` mapping (dev/qa/prod only).
- `TAG_ALLOWED_ROLES` — `acct=roleArn[,roleArn2];acct2=roleArn` allowlist.
  Resources in accounts without a mapping are skipped (not failed).
- `TAG_REQUIRED_TAGS` — default `managedby,createdby`.
- `TAG_DRY_RUN` — default `true`. In dry-run, decisions are logged and no
  tagging API is called. Set `false` to enforce.
- `TAG_MAX_CONCURRENCY` — bounded at 5.
- `TAG_DLQ_NAME` — DLQ name for immediate poison-message moves.
- `TAG_ROLE_NAME` — role assumed in target accounts.
- `TAG_EXTERNAL_ID`, `TAG_LOG_LEVEL` — optional.

## Build, test, package

```
make build     # GOOS=linux GOARCH=arm64 binary -> build/tag-compliance/bootstrap
make test      # go test ./...
make race      # go test -race ./...
make vet fmt-check
make tf-fmt tf-init tf-validate   # terraform fmt -recursive, init -backend=false, validate
```

Deployment (instructions only — not executed by this project):

```
cd examples/basic
terraform init
terraform plan    # review; dry_run = true by default
terraform apply
```

The module zips `build/tag-compliance/` via the `archive` provider, so run
`make build` first, or point `lambda_package_path` at a prebuilt zip.

For real multi-account use: deploy the stack in the hub account, create the
`aws-tag-compliance-role` in each spoke with a trust policy for the hub
Lambda role ARN (output `lambda_role_arn`), and list the spoke role ARNs in
`allowed_cross_account_roles`.

## Operational recovery

1. **Poison messages**: alarm `*-dlq-not-empty` fires. Inspect the DLQ
   (14-day retention), fix or delete the offending message, then use the
   SQS redrive-to-source operation to replay good messages.
2. **Stuck pipeline**: `*-queue-age` alarm means the oldest message is
   >15 min old. Check Lambda errors/throttles alarms, then CloudWatch
   Logs Insights on the function log group: queries filter on
   `"status":"item_failed"` / `"decision"` JSON fields.
3. **Cross-account failures**: `AccessDenied` per record means the spoke
   role trust or policy drifted; the Lambda role may only assume ARNs in
   the configured allowlist.
4. **Dry-run rollout**: deploy with `dry_run = true`, review `decision`
   log events, then flip to `false`.

## Limitations

- Dedup is per-Lambda-container (in-memory with TTL). Two containers can
  both process the same eventID once each; tagging is idempotent, so the
  blast radius is a duplicate API call, not duplicate tags. A DynamoDB
  idempotency table would close the gap at the cost of latency.
- Tag enforcement is post-create: resources exist briefly untagged.
  Pre-creation enforcement belongs in SCPs/tag policies.
- `ec2:CreateTags` / `rds:AddTagsToResource` cannot be resource-scoped in
  IAM (AWS limitation), so the tagger role grants them on `*` — mitigated
  by the role being assumable only by the pipeline.
- The EventBridge rule matches on `eventName`/`source`, not on account;
  account scoping happens in the pipeline (unmapped accounts are skipped).
- `RunInstances` tags supplied at launch are evaluated as "existing tags";
  tags added by other systems after creation are not visible to the
  creation event and are caught only by out-of-band audits.
