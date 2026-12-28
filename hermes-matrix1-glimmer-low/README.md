AWS Multi-Account Tag Compliance Pipeline
==========================================

Architecture
------------
CloudTrail API events (EventBridge, "AWS API Call via CloudTrail") for
ec2 RunInstances, ec2 CreateVolume and rds CreateDBInstance are filtered by an
EventBridge rule, sent to SQS, and consumed by a Go Lambda (provided.al2023,
arm64, AWS SDK v2) via an event source mapping with ReportBatchItemFailures.
The Lambda:

- unwraps the EventBridge envelope and parses the CloudTrail detail
- resolves source account (recipientAccountId, falling back to
  userIdentity.accountId) and awsRegion
- derives createdby from the caller: sessionIssuer.userName, then userName,
  then sessionIssuer ARN / user ARN last segment, then principalId
  (so assumed-role callers are represented by their role/user name)
- maps source account -> environment via configurable accountEnv
  (dev/qa/prod only); unmapped accounts and accounts without an allowlisted
  cross-account role fail that message
- skips Auto Scaling managed instances (AutoScaling principal / service role)
- reads existing tags, preserves existing valid (non-empty) values, reports
  conflicts when an existing required tag differs, and only applies missing
  required tags: environment, managedby, createdby
- handles multiple instances from one RunInstances event, volumes, and
  RDS DB instances (AddTagsToResource with the DBInstance ARN)
- dry-run by default (config dryRun=true): logs planned actions, applies
  nothing. Set dryRun=false to enforce.
- bounded concurrency (maxConcurrency, default 5), context cancellation,
  duplicate suppression by CloudTrail eventID within a batch/process,
  retry with exponential backoff for throttling (MaxRetries, default 3),
  not-found resources are skipped (success), malformed/unsupported events
  fail only their own message (partial batch failure reporting), and other
  errors fail only that message so SQS redelivers it until maxReceiveCount,
  then it goes to the DLQ.

Retry semantics: within a message, transient (throttling/429/503) tag or
describe calls retry with backoff (100ms, 200ms, 400ms... capped 2s).
Non-retryable errors fail immediately. A failed batch item is reported via
BatchItemFailures, so only that SQS message is retried by the event source
mapping (visibility timeout / redrive policy). Successful items are deleted.
DLQ messages are not automatically retried by the Lambda; see recovery below.

IAM / security
--------------
- Lambda execution role: logs + sqs Receive/Delete/GetQueueAttributes on
  this queue only, sts:AssumeRole only into allowlisted source accounts'
  TagPipelineRole.
- Source accounts: deploy terraform/cross-account-role (deploy in each source account)
  account and allows only ec2 Describe/CreateTags and rds
  DescribeDBInstances/AddTagsToResource. Resource-scoped policies are a
  future improvement (tagging APIs generally require Resource "*").
- SQS queue policy: only the EventBridge rule (events.amazonaws.com,
  ArnEquals source rule) may SendMessage.
- EventBridge pattern only matches the three eventNames above.

Build / deploy (operator performs these; this repo was not deployed)
---------------------------------------------------------------------
  ./scripts/build.sh            # produces build/tag-pipeline.zip (bootstrap)
  cd terraform/examples/basic
  terraform init
  terraform plan                # review: dryRun=true by default
  terraform apply

Then deploy cross_account_role.tf in each source account (set
central_account_id), add its account to source_account_ids and
accountEnv/allowedRoles, and re-apply. To enforce, set dryRun=false,
plan, and apply.

Local checks (offline)
----------------------
  gofmt -l .
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform init -backend=false   # in terraform/examples/basic
  terraform validate

Limitations
-----------
- Auto Scaling detection is heuristic (principal/role names containing
  AutoScaling); a real ASG launch not matching those markers would be tagged.
- Existing-tag comparison is case-sensitive on key names as returned by
  EC2/RDS (lowercase environment/managedby/createdby as configured).
- In-memory duplicate suppression only covers a single batch/invocation;
  cross-invocation duplicates are handled idempotently by re-reading tags
  (already-correct tags result in no writes).
- The Go AWS client assumes the cross-account role on every operation
  (no credential caching across calls); acceptable for low volume, but
  latency-sensitive at scale.
- RDS tagging needs the DBInstance ARN; if absent in the event, the client
  resolves it via DescribeDBInstances.
- No remediation of pre-existing untagged resources, no periodic scan,
  no SNS notification (alarms only), no support for other services.

Operational recovery
--------------------
- DLQ: inspect messages (they retain the original SQS body / EventBridge
  envelope). Fix the underlying cause (unmapped account, bad role trust,
  throttling storm) then redrive: change the main queue redrive policy to
  point at the DLQ, or copy DLQ messages back to the main queue, then restore
  the DLQ target. Do not blindly redrive malformed events.
- Partial failures: check Lambda logs (structured JSON: event_id, resource,
  account) and CloudWatch alarms (DLQ depth, Lambda errors, oldest message).
- Dry-run first, watch "dry_run" log lines and conflicts, then flip
  dryRun=false.
