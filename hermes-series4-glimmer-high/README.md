Tag compliance pipeline: CloudTrail -> EventBridge -> SQS -> Go Lambda

What this is
------------
A multi-account AWS tag compliance pipeline. When EC2 RunInstances,
EC2 CreateVolume, or RDS CreateDBInstance is called, CloudTrail delivers
the API event to EventBridge, an EventBridge rule filters it to SQS, and
a Go Lambda (AWS SDK v2) tags the created resources with:

  environment  enforced from a configurable account->environment mapping
               (dev / qa / prod only)
  managedby    configurable, default "tag-compliance-pipeline"
  createdby    derived from the CloudTrail caller: IAM users by userName,
               assumed roles by role name (not the session name), other
               callers by ARN / principalId / account ID

Dry-run is on by default: the Lambda computes and logs the tags it would
apply and makes no tagging API calls. Writes are enabled only by setting
TAG_DRY_RUN=false (Terraform variable dry_run = false).

Architecture
------------
  CloudTrail (API events, per source account/region)
    -> EventBridge (default event bus receives CloudTrail events
       automatically in each account/region; no separate ingestion needed)
    -> EventBridge rule (two rules, one per service, to avoid the
       eventSource x eventName cross-match of a single pattern)
    -> SQS queue (visibility timeout 360s, redrive to DLQ after
       maxReceiveCount = 5 deliveries)
    -> Lambda event source mapping (batch 10, function_response_types
       ["ReportBatchItemFailures"])
    -> Go Lambda:
         parse EventBridge/CloudTrail envelope
         resolve source account and region from the event
         enforce environment from the account mapping
         use the Lambda's own credentials for the handler account, or
         AssumeRole only for allowlisted cross-account roles
         Describe the resource, compute the tag diff, tag only if needed
         report batchItemFailures for failed records only

  DLQ: 14-day retention, alarm on ApproximateNumberOfMessagesVisible >= 1.

  Code layout:
    cmd/lambda/main.go        Lambda entrypoint, partial batch responses
    internal/events           EventBridge / CloudTrail parsing, createdby
    internal/config           environment-variable configuration + validation
    internal/tagging          client interfaces, DesiredTags rules, ASG skip
    internal/processor        batch processing: bounded concurrency (5),
                              duplicate handling, per-resource locking,
                              dry-run, structured logs
    internal/awsclients       AWS SDK v2 adapters + AssumeRole factory
    terraform/module          reusable handler-account module
    terraform/examples/handler          concrete example (dry-run on)
    terraform/examples/cross-account-role   role deployed in target accounts
    fixtures/                 realistic EventBridge message fixtures
    scripts/build.sh          builds dist/tag-compliance.zip (bootstrap)

Tagging rules
-------------
  - Preserve existing valid tags: a non-empty existing createdby or
    managedby is never overwritten.
  - environment is enforced from the account mapping. If a resource
    already carries a different environment tag, that is a conflict: the
    existing value is preserved, the conflict is logged, other missing
    tags are still applied, and the record is NOT failed (so it does not
    retry forever). The result status is "conflict".
  - Auto Scaling managed instances (aws:autoscaling:groupName tag) are
    skipped: launch templates own their tagging.
  - EC2 RunInstances with several instances tags every instance ID found
    in responseElements (requestParameters is the fallback).
  - RDS identifiers are resolved to resource ARNs via DescribeDBInstances
    before AddTagsToResource.
  - A CloudTrail event with errorCode (the API call failed) is skipped
    terminally: no resource was created.
  - Unknown/unsupported event types are skipped terminally.
  - Missing resources (Describe returns nothing / NotFound) are terminal
    skips, not failures, to avoid DLQ loops on deleted resources. Caveat:
    a resource that is not yet visible to Describe is also skipped; in
    practice creation events arrive after the resource exists, but a
    brand-new resource can be eventually consistent. This is a known
    limitation (see below).
  - Duplicate delivery: de-duplicated by EventBridge event ID within a
    process, and idempotent across invocations because an already tagged
    resource needs no tagging call. Concurrent duplicates for the same
    resource serialize on a per-resource lock.

Retry semantics
---------------
  - Throttling / transient errors (Throttling, RequestLimitExceeded,
    ServiceUnavailable, ...) and malformed messages are reported as
    batchItemFailures, so only those SQS messages are retried (visibility
    timeout, then redelivery) and eventually moved to the DLQ after
    maxReceiveCount deliveries. Successful records in the same batch are
    deleted immediately.
  - The SDK adapters map AWS error codes to internal ThrottleError /
    NotFoundError so the processor can distinguish retryable failures from
    terminal skips.
  - Configuration errors (unmapped account, no allowlisted role,
    underivable createdby) fail the record -> DLQ, so operators see them
    instead of silent drops.
  - The Lambda handler returns a whole-invocation error only for bad
    static configuration (caught at startup); a cancelled context reports
    every record as failed.

Concurrency and cancellation
----------------------------
  - At most 5 records are processed concurrently (semaphore). Work
    respects context cancellation: no new work starts after cancellation,
    and per-resource tagging stops between resources.
  - Logs are structured JSON (slog) with eventId, kind, resource,
    account, region, and the computed/applied tag set.

IAM and security
----------------
  - Lambda execution role: logs, sqs Receive/Delete/GetQueueAttributes/
    ChangeMessageVisibility on the one queue, ec2/rds Describe + tagging
    actions, and sts:AssumeRole restricted to the allowlisted role ARNs
    only.
  - Cross-account role (terraform/examples/cross-account-role): trusts
    only the handler Lambda role, and has only ec2/rds Describe + tagging
    actions. The Lambda refuses to assume any role not in
    role_arn_by_account, and validates role ARNs belong to the target
    account.
  - Queue policy: only the two EventBridge rules may SendMessage, guarded
    by an aws:SourceArn condition.
  - Residual wildcard: ec2:CreateTags and rds:AddTagsToResource cannot be
    scoped to specific resource IDs in an IAM policy, so the policies use
    Resource = "*". The controls are the trust policy, the allowlist, and
    the fact that the code only tags resources named in CloudTrail events.

Deployment
----------
  1. Build the artifact (local only, no AWS calls):
       scripts/build.sh
     Produces dist/tag-compliance.zip containing `bootstrap`.
  2. In each target account, deploy terraform/examples/cross-account-role
     with handler_lambda_role_arn set to the handler's lambda_role_arn
     output. Record each resulting role ARN.
  3. Deploy terraform/examples/handler with those role ARNs in
     role_arn_by_account and the account->environment mapping. Start with
     dry_run = true, watch the "dry-run: would tag resource" logs, then
     set dry_run = false and redeploy.
  4. Prerequisites: CloudTrail must be logging API events in each source
     account/region (EventBridge receives them automatically). The
     examples use a local Terraform backend for demonstration; configure
     a remote backend before real use.

Operational recovery
--------------------
  - DLQ alarm fires: inspect the DLQ messages. Causes: malformed message,
    unmapped account, missing allowlist entry, persistent throttling, or
    a resource still not visible. Fix the cause, then redrive:
      aws sqs start-message-movement-task ... (or copy messages back to
      the main queue) - the message format is unchanged, so redriving is
      safe and idempotent.
  - Environment conflict logs: a resource was created with an
    environment tag that disagrees with the account mapping. Decide
    whether the mapping or the resource is wrong; the pipeline never
    overwrites it automatically.
  - Dry-run flip-flops: if a resource is tagged after a dry-run period,
    re-delivery is a no-op (already-tagged check), so toggling dry_run
    does not double-tag.
  - SQS queue oldest-message alarm: Lambda throttling, a bad config
    (whole-invocation error), or a regional outage. Check Lambda error
    logs and alarms first.

Limitations
-----------
  - Only EC2 RunInstances, EC2 CreateVolume, RDS CreateDBInstance.
    Other resource types (EKS, Lambda, S3, ...) are out of scope.
  - No eventual-consistency retry for Describe: a resource not yet
    visible when the event arrives is skipped terminally (see above).
  - Environment conflicts are reported, not auto-resolved.
  - Duplicate detection by event ID is in-process; cross-invocation
    protection relies on the already-tagged check, not on a durable
    dedup store.
  - The awsclients package is not unit-tested against real AWS (by
    design: no live AWS calls in this project); the SDK adapters are
    thin wrappers over Describe/CreateTags/AddTagsToResource, and all
    decision logic is tested offline with fakes.
  - CloudTrail event delivery to EventBridge depends on CloudTrail being
    enabled in each source account/region; this project does not manage
    CloudTrail itself.
  - Single region per deployment for the handler; multi-region handlers
    require one deployment per region (the Lambda uses the event's
    awsRegion, so a handler in one region can tag in other regions via
    the assumed role, but the EventBridge rules are per-region).

Local verification (offline)
----------------------------
  gofmt -l .
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform init -backend=false   (in terraform/examples/handler and
                                  terraform/examples/cross-account-role)
  terraform validate
  scripts/build.sh
