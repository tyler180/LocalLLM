Tag Compliance Pipeline
=======================

A multi-account AWS tag compliance pipeline. CloudTrail API events
arrive through EventBridge, are filtered to resource-creation calls, go
to an SQS queue, and a Go Lambda (AWS SDK v2) applies the required tags
in the account and region where the resource was created.

Handled events:

  - EC2 RunInstances (every instance in instancesSet, not just the first)
  - EBS CreateVolume
  - RDS CreateDBInstance

Required tags:

  - environment: derived from the source account through a configurable
    dev / qa / prod account mapping. Accounts with no mapping are
    rejected (batch-item failure, then DLQ).
  - managedby: from configuration (default "tag-compliance").
  - createdby: derived from the CloudTrail caller. For AssumedRole
    identities the session issuer ARN is used, so a role session does
    not hide the identity that assumed the role. Plain IAM users use
    their ARN; a missing caller identity fails the item.

Preservation and conflicts: existing non-empty tags are preserved. If an
existing environment or createdby differs from the desired value, the
existing value is kept, a structured "tag conflict" warning is logged,
and the message still succeeds - retrying cannot resolve a conflict, so
it must not burn redeliveries. Only missing or empty required tags are
applied.

Auto Scaling: RunInstances calls made by Auto Scaling
(userIdentity.invokedBy = autoscaling.amazonaws.com, or an autoscaling
service-role ARN) are skipped - the launch template / ASG owns those
instance tags.

Dry-run: enabled by default (dry_run = true, TAG_COMPLIANCE_DRY_RUN).
In dry-run the Lambda parses, plans, and logs the tags it would apply,
but makes no tagging API call. Flip it off only after observing plans in
CloudWatch Logs.

Architecture
------------

  Source accounts (dev/qa/prod)
    CloudTrail API events
      -> EventBridge (central account, "AWS API Call via CloudTrail")
         eventName in [RunInstances, CreateVolume, CreateDBInstance]
         eventSource in [ec2.amazonaws.com, rds.amazonaws.com]
      -> SQS main queue (visibility 300s, retention 4 days)
         redrive: maxReceiveCount 3 -> DLQ (retention 14 days)
      -> Lambda event source mapping (batch 10, window 5s)
         function_response_types = ["ReportBatchItemFailures"]
         scaling_config maximum_concurrency = 5
      -> Go Lambda (provided.al2023, arm64, handler "bootstrap")
         handler concurrency is bounded to 5 in-flight messages
         per invocation, with context cancellation respected
         -> STS AssumeRole (allowlisted role only) for cross-account
            tagging, or direct tagging in the central account
         -> ec2:CreateTags (instances and volumes)
         -> rds:AddTagsToResource (resource name built as an ARN)

The Lambda role itself is granted only: logs for its own log group, SQS
receive/delete on its queue, and sts:AssumeRole on exactly the
allowlisted role ARNs. Tagging APIs (ec2:CreateTags,
rds:AddTagsToResource) are granted only to the assumed cross-account
roles, which trust only the central account. The SQS queue policy allows
EventBridge (events.amazonaws.com) to send, scoped by
aws:SourceAccount, plus the Lambda role to receive/delete.

Retry and failure semantics
---------------------------

  - Throttling / 429 / 503 / not-found races / 5xx-style errors from a
    tagging call are retried inside the invocation: up to 3 attempts
    (configurable MaxAttempts), exponential backoff (100ms base,
    doubling) with jitter. If retries are exhausted the batch item is
    reported as failed, so SQS redelivers it (up to maxReceiveCount,
    then DLQ).
  - Non-retryable errors (AccessDenied, malformed messages, unknown
    account mapping, non-allowlisted account, no caller identity) fail
    the batch item immediately without internal retries. They will
    exhaust maxReceiveCount and land in the DLQ rather than being
    retried forever; fix the configuration and redrive (below).
  - Unsupported event types and Auto Scaling events succeed as skips:
    the record is deleted, not retried.
  - Conflicts succeed (see above).
  - Partial batch failures: the Lambda returns
    events.SQSEventResponse.BatchItemFailures for only the failed
    message IDs. SQS deletes the rest. A mixed batch (good, malformed,
    missing resource) is covered by tests.
  - Duplicates: EventBridge/SQS delivery is at-least-once. The handler
    de-duplicates by CloudTrail eventID in memory (in-flight duplicates
    wait for the first attempt; a duplicate after success is a no-op).
    This is best-effort per process, not durable. Idempotency also
    comes from tag preservation: a re-delivered event for an already
    tagged resource plans no changes and makes no API call.
  - Structured logs: JSON via log/slog, one record per decision, with
    message_id, event_id, account, region, resource, kind, dry_run,
    applied tags, and conflict details.

Limits and limitations
----------------------

  - Only the three event types above. Other create APIs (e.g.
    EC2 CreateImage, RDS CreateDBCluster) are not handled.
  - Tags are derived only from the CloudTrail request parameters
    (TagSpecifications / Tags). If the resource was created without
    tags in the request, or tags were added after creation, the
    handler cannot see them and may re-apply or report a conflict.
    CreateTags / AddTagsToResource are additive; this pipeline does
    not delete or correct tags that do not match the policy.
  - Cross-account roles use Resource = "*" for the two tagging
    actions. That is the practical granularity for CreateTags (which
    takes resource IDs, not ARNs, in the request); scope by action
    only. Review before broadening.
  - In-memory de-duplication is lost on process recycle; SQS
    redelivery is still safe via tag preservation, but a duplicate
    arriving in a new process can re-issue a tagging call for an
    already-tagged resource (a no-op plan when tags match).
  - No state store / audit table is provided. Compliance evidence is
    the Lambda's structured logs and CloudWatch alarms.
  - The EventBridge rule lives in the central account. Source accounts
    must have CloudTrail enabled with EventBridge integration and a
    shared / organization trail delivering to the central account;
    that trail setup is out of scope for this module.
  - RDS tagging uses AddTagsToResource with an ARN built from
    region + account + DBInstanceIdentifier. If your identifier
    handling differs (e.g. already an ARN in the event), the
    real tagger passes ARNs through unchanged.

Deployment
----------

1. Build the Lambda zip (Linux/arm64, provided.al2023):

     ./scripts/build.sh        # writes dist/tag-compliance.zip

2. Deploy the cross-account role in EACH source account (separate
   Terraform state per account):

     cd examples/source-account
     terraform init
     terraform apply \
       -var central_account_id=<central-account-id> \
       -var source_account_id=<this-account-id>

3. Deploy the central stack (EventBridge, SQS, Lambda, alarms):

     cd examples/complete
     terraform init
     terraform plan \
       -var central_account_id=<central-account-id> \
       -var alarm_topic_arn=<optional-sns-topic-arn>
     terraform apply ...

   The example sets dry_run = true. Observe the dry-run plans in
   CloudWatch Logs, then set dry_run = false and re-apply.

4. Verify: create a test EC2 instance / volume / DB instance in a dev
   account, watch the queue depth return to zero, and confirm the
   environment / managedby / createdby tags on the resource. Check the
   DLQ is empty.

Local checks (no AWS calls, no credentials read):

  gofmt -l .
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform init -backend=false   # in each example / module directory
  terraform validate              # after init

The Go tests use a fake tagger and the fixtures in testdata/. They cover
multi-instance RunInstances, EBS, RDS, assumed-role createdby, Auto
Scaling skip, conflict preservation, dry-run, throttling retry,
non-retryable errors, concurrent duplicate delivery, a mixed batch
with partial failures, the concurrency bound of 5, and context
cancellation.

Operational recovery
--------------------

  - DLQ not empty (alarm tag-compliance-dlq-not-empty): inspect the DLQ
    messages. Most common causes: an account missing from
    account_environment_map or the role allowlist, a role that does not
    exist / does not trust the central account, or a malformed event.
    Fix the configuration, then redrive:

      aws sqs start-message-migration --queue-url <dlq-url> \
        --destination-queue-url <main-queue-url>

    (or use the SQS console "Redrive" action). Do not redrive before
    fixing the cause - the same messages will fail again and return
    to the DLQ.
  - Queue age alarm (ApproximateAgeOfOldestMessage > 300s): Lambda
    errors or throttling. Check the Lambda error alarm and logs;
    reduce the blast radius by checking for a bad deploy, then watch
    the queue drain. If throttling persists, lower batch_size /
    maximum_concurrency in the event source mapping.
  - Lambda error alarm: check structured logs for "tagging failed" /
    "cannot plan tags". AccessDenied usually means the assumed role is
    missing or its policy does not allow the tagging action.
  - Tag conflicts: these are warnings, not failures. They indicate a
    resource was created with a pre-existing environment / createdby
    that disagrees with the account mapping or caller. Decide whether
    the mapping or the creation path is wrong; the pipeline will not
    silently overwrite either.
  - Rollback: re-apply with dry_run = true to stop all tagging
    immediately while investigating. To remove the pipeline, destroy
    the central stack and then the per-source-account roles.

Layout
------

  cmd/lambda/                 Lambda entrypoint (aws-lambda-go)
  internal/compliance/        CloudTrail parsing, tag planning, policy
  internal/handler/           SQS batch handling, concurrency, retries
  internal/tagging/           Tagger interface, SDK v2 real tagger
  testdata/                   Realistic CloudTrail/EventBridge fixtures
  terraform/modules/tag-compliance/        Central stack module
  terraform/modules/tag-compliance-role/   Per-source-account role
  examples/complete/          Central example (dev/qa/prod)
  examples/source-account/    Role-only example for a source account
  scripts/build.sh            Builds dist/tag-compliance.zip
