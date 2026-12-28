Tag Compliance Pipeline
========================

Architecture
------------
CloudTrail (management events, API calls) -> EventBridge rule
(allowlist: RunInstances, CreateVolume, CreateDBInstance) -> SQS queue
-> Lambda (Go, AWS SDK v2, provided.al2023, arm64) event source mapping
with ReportBatchItemFailures -> tag enforcement via EC2/RDS APIs.

The Lambda resolves the source account from CloudTrail userIdentity,
maps it to dev/qa/prod via ACCOUNT_ENVIRONMENTS_JSON, derives createdby
from the caller (assumed-role session name when type=AssumedRole, else
userName, else ARN leaf), sets managedby, preserves existing valid tags,
reports environment conflicts without overwriting, skips Auto Scaling
managed instances (aws:autoscaling:groupName tag present), and defaults
to dry-run (DRY_RUN=true) so no tags are written until explicitly enabled.

Cross-account access uses allowlisted roles only (ALLOWED_ROLE_ARNS /
ROLE_ARN_BY_ACCOUNT_JSON). A configured role that is not allowlisted is a
hard failure, not a silent skip.

Semantics
---------
- Duplicates: in-process message-ID dedup; a duplicate returns outcome
  duplicate and is acknowledged (not reported as a batch failure).
- Missing resources: outcome not-found, acknowledged (terminal).
- Malformed / unsupported events: malformed / unsupported, acknowledged.
- Unmapped account, missing client, apply failure, non-throttling API
  errors: outcome failed and the message ID is reported in
  BatchItemFailures so SQS retries it, then DLQ after maxReceiveCount=3.
- Throttling: retried up to MaxAttempts (default 3) with linear backoff
  (100ms, 200ms, ...), checked with context cancellation.
- Concurrency: ProcessBatch uses a semaphore of 5; batch order in the
  results slice is preserved.
- Structured logs: JSON via slog, one line per processed message and one
  per batch result.

Retry / partial failure
-----------------------
Lambda event source mapping uses function_response_types =
["ReportBatchItemFailures"]. Only outcome=failed messages are returned
as failures; everything else is deleted from the queue. DLQ messages
should be inspected, fixed (e.g. add a missing account mapping, fix a
role trust policy), then redriven with a message-move activity, not
blindly replayed: replaying a message whose resource no longer exists
will again be not-found (acknowledged).

Operational recovery
--------------------
- DLQ not empty / Lambda Errors alarms fire: check CloudWatch Logs for
  outcome=failed details, fix config/roles, then redrive the DLQ.
- Environment conflict: a resource already tagged with a different
  environment is left untouched and logged as conflict; resolve by
  deciding the correct environment and re-tagging out of band.
- Dry-run to live: deploy with DRY_RUN=true, observe logs for a period,
  then flip DRY_RUN=false and redeploy the Lambda env var.

Limitations
-----------
- Offline-first: the AWS clients in internal/awsclient are not exercised
  against live AWS in this project. The core policy logic is unit-tested
  with fakes; assume-role client caching per (account, region) in
  cmd/lambda is a seam (assumeClients) and single-region client
  construction is used as the default path.
- Dedup is in-process only; it does not survive Lambda container reuse
  boundaries. SQS at-least-once delivery is tolerated because tagging is
  idempotent (only missing/invalid required tags are written).
- RDS tag reading uses ListTagsForResource with an ARN built from
  region/account/identifier; some RDS shapes (e.g. read replicas) may
  need additional handling in production.
- EC2/RDS IAM policies use Resource="*" because these APIs do not
  support resource-level conditions for all actions; scope is limited
  by the allowlisted AssumeRole and by only tagging the three event
  types.

Build and deploy
----------------
  ./scripts/build.sh
  cd examples/prod
  terraform init
  terraform plan
  terraform apply

Local checks (no AWS contact):
  gofmt -l .
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform init -backend=false
  terraform validate
