AWS multi-account tag compliance pipeline.

Architecture:
  CloudTrail (API events, management events) -> EventBridge rules filtered
  by source (aws.ec2 / aws.rds) and eventName (RunInstances, CreateVolume,
  CreateDBInstance) -> SQS (visibility 300s, redrive maxReceiveCount=5 to DLQ)
  -> Lambda (Go, AWS SDK v2, batch 10, ReportBatchItemFailures, partial
  failures returned as batchItemFailures) -> cross-account AssumeRole into
  allowlisted accounts only -> EC2 CreateTags (instances/volumes) and
  RDS AddTagsToResource.

The Lambda enforces, per created resource:
  - environment, derived from a configurable account->dev|qa|prod mapping
    (accounts not in the mapping are failed, not defaulted);
  - managedby (from MANAGED_BY env var);
  - createdby, derived from the CloudTrail caller (userIdentity): for
    AssumedRole the session name after the last "/" in the ARN (e.g. the
    deployer identity), for IAMUser the userName, else principalId.
Existing valid (non-empty) tags are preserved; conflicting non-empty values
are logged as conflicts and left untouched. Auto Scaling-managed instances
(tag aws:autoscaling:groupName present) are skipped entirely. Dry-run is
the default (DRY_RUN unset or "true"); set DRY_RUN=false only after testing.

Concurrency is bounded to 5 in-process (semaphore). Duplicate SQS bodies in
one batch are de-duplicated before processing. Missing resources (Describe /
ListTags returns nothing) are skipped without failing the batch item.
Malformed messages, unknown accounts, and tagging errors are returned as
batchItemFailures so SQS retries them; after maxReceiveCount they move to
the DLQ. Structured JSON logs (slog) record account, region, event, resource
IDs, preserved/conflicting tags, and dry-run decisions. Cancellation is
respected via context.Context passed into every AWS call and the batch loop.

Retry semantics: SQS is at-least-once; EventBridge->SQS delivery and Lambda
retries may duplicate events. Idempotency is by re-checking existing tags:
already-tagged resources are a no-op. Partial batch failures requeue only
the failed message IDs. Throttling errors surface as batchItemFailures and
are retried by SQS with backoff; no in-process retry loop is implemented
(deliberately: the queue is the retry mechanism).

Build:
  sh scripts/build.sh          # produces build/tag-lambda.zip (linux/amd64)
  cd terraform/examples/complete
  terraform init
  terraform plan               # supply your own real account IDs first
  terraform apply              # only when intentionally deploying

Local checks (no AWS access):
  gofmt -l .
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform init -backend=false
  terraform validate

Limitations:
  - EventBridge event_pattern in the module uses a widened ec2 pattern plus
    a separate RDS rule; the Lambda re-validates eventName. Some CloudTrail
    deliveries nest detail differently; ParseSQSMessage handles both the
    envelope-detail and nested-detail shapes but real payloads should be
    verified against a sample in your account.
  - RDS tagging requires the resource ARN built from region/account/id;
    ListTagsForResource failures other than NotFound fail the batch item.
  - The Go client assumes a role per account via ROLE_ARN_TEMPLATE; target
    accounts must trust the pipeline account and allow only this role.
  - No in-process throttling/backoff; rely on SQS redrive + DLQ alarms.
  - EC2/RDS tag reads happen per batch item; very large multi-instance
    events are processed as one batch item.

Operational recovery:
  - DLQ non-empty alarm fires: inspect DLQ messages, fix mapping/config,
    then redrive (SQS StartMessageMoveTask or manual re-send). Do not delete
    DLQ messages until the underlying cause (unknown account, missing
    resource, throttling) is understood.
  - Lambda Errors alarm: check CloudWatch Logs for structured error fields
    (parse failure vs tagging failure vs unmapped account).
  - Rollback: set DRY_RUN=true (default), then revert the Lambda code/zip.
    Tags already applied are not removed automatically.
