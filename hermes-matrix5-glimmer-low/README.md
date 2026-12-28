Tag Compliance Pipeline
========================

Architecture
------------
CloudTrail API events (RunInstances, CreateVolume, CreateDBInstance) are
delivered by EventBridge to an SQS queue (event pattern filters on source
aws.ec2 / aws.rds and detail.eventName). A Go Lambda (AWS SDK v2,
provided.al2023, arm64) consumes the queue via an event source mapping
with function_response_types = ["ReportBatchItemFailures"], so only
failed messages are retried; successes are deleted individually.

For each event the Lambda:
  1. Parses the EventBridge/CloudTrail envelope, extracting the source
     account (userIdentity.accountId) and region (awsRegion).
  2. Derives createdby from the caller: for AssumedRole the session name
     (the part after the final '/' in the STS ARN); for IAMUser the
     userName; otherwise principalId.
  3. Looks up environment from a configurable account->dev/qa/prod map.
     Unmapped accounts are skipped (logged, not failed).
  4. Checks the cross-account role name against an allowlist, then
     assumes it in the source account (STS, ExternalId = central account
     ID). Same-account calls use the Lambda's own credentials.
  5. Reads existing tags. Existing non-empty values for environment /
     managedby / createdby are preserved; a differing existing value is
     logged as a conflict and not overwritten. Missing keys are written
     (unless dry-run).
  6. Skips Auto Scaling managed EC2 instances (aws:autoscaling:groupName
     tag) and resources that no longer exist (NotFound -> skip, not a
     batch failure).
  7. Writes environment, managedby, and createdby via EC2 CreateTags
     (instances/volumes) or RDS AddTagsToResource.

Dry-run is the default (dry_run = true in Terraform): the Lambda computes
and logs would_write tags but performs no writes. Set dry_run = false to
enforce.

Concurrency is bounded to 5 in-flight messages (semaphore). Processing
respects context cancellation; cancelled in-flight messages are reported
as batch item failures for redrive.

Retry semantics
---------------
- Retryable (throttling, 5xx-style errors, transport errors): the
  message ID is included in batchItemFailures, so SQS redrives it.
  After maxReceiveCount = 3 it moves to the DLQ (14-day retention).
- Missing resource / ASG-managed / unmapped account: treated as success
  (skip) — no redrive, no DLQ.
- Malformed message / unsupported event: reported as a batch item
  failure so it eventually lands in the DLQ for inspection.
- Duplicate delivery: an in-memory seen set keyed by event ID + account
  + region suppresses reprocessing within a warm container. Duplicate
  writes are idempotent (same desired tags), and a failed first attempt
  is not marked seen, so redelivery can still succeed.

IAM and queue policies
----------------------
- Central Lambda role: sqs Receive/Delete/GetQueueAttributes on the one
  source queue, sts:AssumeRole only on the configured source-account
  role ARNs, and logs:*. No EC2/RDS permissions in the central account.
- Source-account role (modules/cross-account-role): trusts only the
  central Lambda role (ExternalId = central account ID), with
  ec2:DescribeInstances/DescribeVolumes, ec2:CreateTags,
  rds:DescribeDBInstances, rds:AddTagsToResource on "*".
- SQS queue policy: only the EventBridge rule (ArnEquals source ARN)
  may SendMessage; only the Lambda role may Receive/Delete.

Alarms: DLQ depth > 0, Lambda Errors > 0, and ApproximateAgeOfOldestMessage
> 300s on the main queue.

Layout
------
  cmd/lambda/main.go          Lambda entrypoint
  internal/config             JSON config parsing/validation
  internal/event              CloudTrail/EventBridge parsing
  internal/tagging            Tag computation, preservation, conflicts
  internal/handler            SQS batch handling, partial failures
  internal/awsclient          AWS SDK v2 client (EC2/RDS/STS)
  terraform/modules/tag-pipeline       Central account stack
  terraform/modules/cross-account-role Source account role
  terraform/examples/complete          Concrete example (3 accounts)
  testdata/fixtures/                   Realistic CloudTrail fixtures

Build and deploy (never run in this benchmark environment)
----------------------------------------------------------
  ./scripts/build.sh          # produces build/lambda.zip (arm64)
  cd terraform/examples/complete
  terraform init
  terraform plan -var dry_run=true
  terraform apply             # deploy with dry-run first
  # after verifying CloudWatch logs show would_write entries:
  terraform apply -var dry_run=false

Per source account, deploy terraform/modules/cross-account-role with
central_account_id and central_role_arn set to the central Lambda role.

Local checks (offline, no AWS access)
-------------------------------------
  gofmt -l .
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform init -backend=false   # per terraform directory
  terraform validate

Limitations
-----------
- Tagging is best-effort eventual: CloudTrail delivery and EventBridge
  routing have latency; resources created before the rule exists are
  not retroactively tagged.
- createdby is derived from the CloudTrail caller; if the caller is
  anonymous or the identity lacks accountId, the event is rejected.
- Existing tags are preserved even when they disagree with the account
  mapping (reported as conflicts) — the pipeline never overwrites a
  human-supplied value. Operators must fix conflicts manually.
- The in-memory duplicate set is per warm container; cross-container
  duplicates rely on idempotent writes.
- Resource IDs are taken from responseElements; if a creation API
  returns no identifier, the event is rejected (DLQ path).
- Volume tagging uses EC2 CreateTags; RDS uses AddTagsToResource.
  Other resource types (S3, Lambda, ...) are not handled.

Operational recovery
--------------------
- DLQ messages: inspect with the SQS console/CLI, fix the cause
  (bad event shape, missing role trust, unmapped account), then
  redrive: aws sqs start-message-move-task --source-arn <dlq> --destination-arn <main>
- Throttling: failed messages redrive automatically (maxReceiveCount 3);
  raise the Lambda's batch size / reduce concurrency if throttling is
  persistent, and check source-account API quotas.
- Dry-run verification: deploy with dry_run=true, confirm structured
  logs (would_write entries) for representative events, then flip to
  dry_run=false and watch the Lambda Errors and DLQ alarms.
- Rollback: terraform apply -var dry_run=true restores read-only mode;
  terraform destroy removes the central stack (source-account roles are
  separate deployments and remain until destroyed there).
