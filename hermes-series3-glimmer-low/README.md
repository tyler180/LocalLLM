AWS multi-account tag compliance pipeline
==========================================

Architecture
------------
CloudTrail (AWS API Call via CloudTrail) -> EventBridge rule -> SQS queue
-> Lambda (Go, AWS SDK v2) -> per-source-account assumed role -> EC2 / RDS
tagging APIs.

The EventBridge rule only matches ec2 RunInstances, ec2 CreateVolume and
rds CreateDBInstance. SQS buffers events and a dead-letter queue (DLQ)
receives messages that fail max_receive_count times. The Lambda event
source mapping uses ReportBatchItemFailures, so only failed records in a
batch are retried by SQS; successful records are deleted.

For each event the Lambda:
  1. Parses the CloudTrail detail and extracts resource IDs (all instances
     from a multi-instance RunInstances call included).
  2. Resolves the source account (userIdentity.accountId) and region
     (awsRegion). Accounts without an environment mapping or without an
     allowlisted cross-account role fail only that record.
  3. Derives `createdby` from the caller: AssumedRole -> role name from
     the principal ARN (e.g. DeployRole), IAMUser -> userName, Root ->
     root@<account>. Records with no derivable caller fail.
  4. Looks up existing tags, skips resources carrying
     aws:autoscaling:group/name (Auto Scaling managed), and plans only
     the missing required tags: environment (from the account mapping),
     managedby, createdby. Existing non-empty tags are preserved;
     mismatches are logged as conflicts and never overwritten.
  5. Dry-run is the default (DRY_RUN=true): it logs what it would apply
     and makes no mutating calls. Set DRY_RUN=false to enforce.

Concurrency is bounded to 5 in-flight records, the handler respects
context cancellation, and throttling-class errors are retried with
exponential backoff and jitter (max attempts configurable). Duplicate
delivery is de-duplicated within a batch by CloudTrail eventID;
EventBridge/SQS delivery is at-least-once, so this is a best-effort
guard, not a global idempotency store. Missing resources, malformed
messages and unmapped accounts fail the individual record (partial
batch failure) and are redriven to the DLQ after maxReceiveCount.

Retry semantics
---------------
- In-handler retries: only throttling/transient errors (Throttling,
  RequestLimitExceeded, ServiceUnavailable, RequestTimeout, InternalError
  class) are retried, up to MaxAttempts, with exponential backoff.
  Non-retryable errors (parse errors, missing resource, unmapped account)
  fail the record immediately.
- SQS-level retries: records reported in batchItemFailures are made
  visible again after the visibility timeout, up to max_receive_count,
  then moved to the DLQ.
- DLQ redrive: inspect the DLQ, fix the cause (e.g. add an account
  mapping or role), then redrive with
  `aws sqs start-message-move-task` or by copying messages back to the
  main queue. Messages that are permanently malformed should be purged
  after inspection rather than redriven blindly.

Layout
------
  lambda/                 Go module (cmd/tagcompliance, internal/*)
  terraform/modules/tag-pipeline/  reusable module
  terraform/examples/basic/        concrete example (placeholder accounts)
  fixtures/               realistic CloudTrail/EventBridge JSON
  scripts/build.sh        builds build/tag-compliance.zip (linux/arm64)

Build and deploy (operator steps; not performed in this build)
--------------------------------------------------------------
  sh scripts/build.sh
  cd terraform/examples/basic
  terraform init
  terraform plan  -var central_account_id=<central> -var lambda_zip_path=../../build/tag-compliance.zip
  terraform apply ...
Deploy the module once more in each workload account to create that
account's TagCompliance cross-account role (trusts the central account
with an external ID), then verify DRY_RUN=true behaviour in logs before
flipping DRY_RUN=false.

Limitations
-----------
- Tagging happens after the API call; there is a window where a resource
  is untagged. Resources created by APIs other than the three above are
  not handled. RDS tagging uses AddTagsToResource on the DB instance
  identifier; some RDS resource types (e.g. parameter groups) are out of
  scope.
- Cross-account clients are cached per invocation only; assumed-role
  credentials expire (900s) and a long-running invocation can outlive
  them.
- EC2 DescribeTags / RDS ListTagsForResource are paginated in AWS; the
  current client reads the first page only (fine for the small tag sets
  this pipeline manages, but a known limitation).
- `createdby` for AWSService callers is the service principal; for
  accounts whose caller identity is unusual, the derived value may not
  be a human name.
- No global dedup across invocations: duplicates across separate SQS
  batches will re-run the (idempotent-ish) tag plan; conflicts are
  preserved rather than overwritten.

Operational recovery
--------------------
- DLQ depth > 0 or Lambda Errors alarm: check CloudWatch logs for the
  record-level error (unmapped account, missing role, NotFound,
  throttling). Fix configuration, then redrive the DLQ.
- Queue age alarm: check Lambda concurrency / errors and SQS visibility
  timeout (300s) versus Lambda timeout (120s).
- Stuck dry-run: confirm DRY_RUN is actually false in the deployed
  environment variables before expecting tags to change.
- Rollback: set DRY_RUN=true (or redeploy the previous zip) and, if
  needed, detach the event source mapping; already-applied tags are
  not removed by this pipeline.

Local verification (offline only)
---------------------------------
  cd lambda && gofmt -l . && go vet ./... && go test -race ./...
  terraform fmt -recursive
  terraform -chdir=terraform/examples/basic init -backend=false
  terraform -chdir=terraform/examples/basic validate
No AWS credentials are read and no live AWS APIs are contacted by the
tests; the handler tests use fake resource clients.
