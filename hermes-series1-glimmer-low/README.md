Tag Compliance Pipeline
=======================

CloudTrail API events delivered through EventBridge to SQS, consumed by a Go
Lambda (AWS SDK v2) that applies environment / managedby / createdby tags to
newly created resources.

Handled events:
- EC2 RunInstances (all instances in instancesSet.items, requestParameters,
  falling back to responseElements)
- EBS CreateVolume (requestParameters.volumeId)
- RDS CreateDBInstance (requestParameters.dbInstanceIdentifier; the Lambda
  resolves the instance ARN with DescribeDBInstances before tagging)

Architecture:
  CloudTrail (management events) -> EventBridge rule -> SQS -> Lambda
  (event source mapping, ReportBatchItemFailures) -> EC2/RDS tagging APIs,
  assuming an allowlisted cross-account role when the source account differs
  from the Lambda account.

Tag rules:
- environment is derived from a configurable account->environment mapping
  (dev/qa/prod). Accounts not in the mapping are rejected (batch item fails).
- managedby is configurable (default: tag-compliance).
- createdby is derived from the CloudTrail caller: for assumed roles, the
  sessionIssuer userName (falling back to the issuer ARN / principalId);
  for IAM users, userName; otherwise principalId.
- Existing non-empty tags are preserved. If an existing environment /
  managedby / createdby differs from the derived value, the existing value
  is kept and a structured-log conflict entry is emitted.
- Auto Scaling managed instances are skipped (AWSService identity whose
  principalId mentions autoscaling).
- Dry-run is the default (DRY_RUN=true): the Lambda reads current tags,
  computes the planned change, logs it, and makes no mutating calls.
  Set DRY_RUN=false to apply.
- Duplicate delivery: messages are de-duplicated in-process by
  account|region|kind|resource|eventID while a tag operation is in flight;
  reprocessing after completion is idempotent because already-set tags are
  preserved and only missing tags are written.
- Missing resources (Describe returns nothing) are logged and skipped, not
  treated as failures.
- Malformed messages and unmapped accounts fail only that batch item
  (partial batch failure reporting); the rest of the batch succeeds.
  SQS redrives failed items up to maxReceiveCount, then moves them to the DLQ.
- Throttling-class errors (ThrottlingException, RequestLimitExceeded,
  429/503, ...) are retried with exponential backoff (max 3 retries, base
  100ms, configurable). Other errors fail the batch item immediately.
- Concurrency is bounded to 5 in-flight records; context cancellation stops
  new work and aborts in-progress retries.
- Structured JSON logs via log/slog on stdout.

Layout:
- cmd/lambda/main.go         Lambda entrypoint
- internal/handler/          EventBridge/CloudTrail parsing and batch processing
- internal/tagging/          Tagger interface and factory
- internal/clients/          AWS SDK v2 EC2/RDS/STS implementations
- internal/config/           Environment-based configuration
- modules/tag-pipeline/      Reusable Terraform module (queue, DLQ, rule,
                             Lambda, event source mapping, least-privilege IAM,
                             queue policies, alarms)
- examples/terraform/        Concrete example: dev/qa/prod account mapping,
                             dry_run=true
- testdata/fixtures/         Realistic EventBridge/CloudTrail fixtures
- scripts/build.sh           Builds build/bootstrap.zip (linux/arm64)

Deployment (operator, not performed by this project):
  1. scripts/build.sh
  2. Configure a Terraform backend (the example has none; use
     terraform init -backend=false only for offline validation).
  3. terraform plan / apply with real account IDs and role ARNs.
  4. Create the cross-account TagComplianceRole in each source account with
     a trust policy allowing the Lambda account to assume it, and grant it
     only ec2:DescribeTags, ec2:CreateTags, rds:DescribeDBInstances,
     rds:ListTagsForResource, rds:AddTagsToResource.
  5. Deploy with dry_run=true first; verify logs show planned tags; then set
     dry_run=false.
  6. Monitor the DLQ depth and Lambda error alarms.

Operational recovery:
- DLQ: inspect messages, fix the cause (mapping, permissions, or a
  permanently missing resource), then redrive the DLQ back to the main queue.
  Messages that repeatedly fail due to a genuinely missing resource are
  skipped, not DLQ'd, so DLQ growth indicates real errors.
- Duplicate delivery after a redrive is safe: tag writes are idempotent and
  existing tags are preserved.
- If a tag conflict is logged, decide whether the existing value is
  intentional; the pipeline will not overwrite it automatically.

Limitations:
- Only the three event types above are handled; other resource types are
  out of scope and would fail as unsupported eventName.
- EventBridge event patterns cannot filter on nested
  requestParameters.instancesSet; the rule narrows to the EC2/RDS services
  and non-read-only, non-Delete calls, and the Lambda filters eventName.
  This means some irrelevant events reach the queue and fail as
  unsupported; widen the pattern or add eventName filtering where possible.
- RDS DescribeDBInstances errors other than "no instances" fail the batch
  item (retryable errors are retried).
- EC2/RDS tagging is not transactional across multiple instances: if one
  instance fails, earlier instances in the same event may already be tagged.
- The in-process duplicate guard only coalesces duplicates within one
  invocation; cross-invocation duplicates rely on idempotent tag writes.
- Assumed-role createdby derivation depends on CloudTrail recording a
  sessionIssuer userName; when absent, the issuer ARN is used.
- No AWS credentials were read and no live AWS APIs were contacted while
  building this project; all Go tests use in-memory fakes.

Local checks:
  gofmt -l .
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform -chdir=examples/terraform init -backend=false
  terraform -chdir=examples/terraform validate
