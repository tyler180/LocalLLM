# AWS multi-account tag compliance pipeline

CloudTrail API events (EC2 RunInstances, EBS CreateVolume, RDS
CreateDBInstance) are delivered through EventBridge to SQS, then consumed
by a Go Lambda (AWS SDK v2) that enforces:

- environment: from a configurable account-ID -> dev/qa/prod mapping
  (unmapped account => batch-item failure, never guessed)
- managedby: tag-compliance (applied only when missing)
- createdby: derived from the CloudTrail caller: AssumedRole session
  name (or Role/Session from the ARN), IAM user name, or "root"

Existing non-empty tags are preserved. If an existing required tag
differs from the desired value a conflict is logged and the existing
value is kept. Auto Scaling-managed RunInstances (AutoScalingGroup
marker in request/response parameters) are skipped. Dry-run is the
default (DRY_RUN=true / dry_run=true); no ApplyTags calls are made.

## Architecture

  CloudTrail API calls -> EventBridge rules (eventName filter)
    -> SQS (visibility 120s, DLQ maxReceiveCount 5)
    -> Lambda event source mapping (batch 10, ReportBatchItemFailures)
    -> handler: parse, resolve source account/region, allowlisted
       cross-account AssumeRole, fetch existing tags, merge, apply
       missing required tags with throttling retries (3 attempts,
       exponential backoff, context cancellation respected).

Concurrency inside a batch is bounded to 5 goroutines with a semaphore.
Duplicate deliveries (same eventID + resource) within a batch are
deduplicated. Partial batch failures are returned via
BatchItemFailures so only failed messages are retried/redriven.

## Build / package / deploy (operator, not run here)

  gofmt -l . ; go vet ./... ; go test -race ./...
  GOOS=linux GOARCH=arm64 go build -o build/bootstrap ./cmd/lambda
  zip build/bootstrap.zip build/bootstrap
  cd terraform/examples
  terraform init
  terraform plan -var lambda_zip_path=../../build/bootstrap.zip
  terraform apply   # only when intentionally deploying

## Terraform

Reusable module: terraform/modules/tag-pipeline (SQS + DLQ + queue
policy, EventBridge rules/targets, least-privilege Lambda role,
event source mapping, DLQ alarm, optional SNS email). Concrete example:
terraform/examples/main.tf with sample account mappings and
allowlisted role ARNs. Cross-account roles themselves must be created
in each target account (trust: the pipeline Lambda role's account).

## Retry / failure semantics

- Throttling (Throttling/RequestLimitExceeded/TooManyRequests) on
  Get/Apply: retried up to 3 attempts with backoff, then batch-item
  failure -> SQS redrive -> DLQ after maxReceiveCount.
- Missing resource, unmapped account, underivable createdby, malformed
  JSON, no extracted resource: batch-item failure (visible in logs).
  These are treated as failures for observability; permanent errors
  will exhaust redrive and land in the DLQ.
- Cancellation: in-flight processing stops; unprocessed messages
  return as failures.

## Limitations

- RDS tagging requires resolving the DBInstanceIdentifier to an ARN
  via DescribeDBInstances; instance rename between event and processing
  can fail.
- Auto Scaling detection is a heuristic marker check, not a Describe
  AutoScalingGroups lookup.
- The handler core is unit-tested with a mock Tagger. The production
  awsclient.Client and Lambda entrypoint build against SDK v2, but the
  per-account AssumeRole wiring in cmd/lambda is a marked TODO: the
  shipped main uses a placeholder Tagger, so do not deploy it as-is
  without wiring awsclient.AssumeRole per source account.
- No stateful idempotency store: deduplication is within a single
  batch only; redelivery after success is handled by existing-tag
  preservation / no-op when tags already match.

## Operational recovery

- DLQ not empty alarm fires; inspect DLQ messages, fix mapping/role
  allowlist or resource state, then redrive via
  aws sqs start-message-mover-task (or copy messages back to the main
  queue). Do not delete DLQ messages until the underlying cause is
  fixed, as that loses the audit trail.
- Dry-run first in a new account, verify logs show "would apply",
  then flip dry_run=false and redeploy.
