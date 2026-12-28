AWS multi-account tag compliance pipeline
==========================================

A Go Lambda (AWS SDK v2) that tags EC2 instances, EBS volumes, and RDS
DB instances created via CloudTrail API events, delivered through
EventBridge to a central SQS queue. The Lambda assumes a least-privilege
cross-account role in the source account and writes only the tags that
are missing.

This repository is developed and tested locally only. No credentials
were read, no live AWS API was called, and nothing was deployed during
development. All checks run offline except Go module and Terraform
provider downloads (dependency caches).

Architecture
------------

    Source account(s)                         Central account
    ----------------                         ----------------
    CloudTrail API events                    SQS queue (main)
        |                                        ^   \
        v                                        |    \ redrive after
    EventBridge rule (source module)  --------+     maxReceiveCount
    (filters: RunInstances, CreateVolume,     |            |
     CreateDBInstance; excludes errorCode)    |            v
        |                                        |        SQS DLQ
        +-- aws.ec2 / aws.rds events ----------->|
                                                   v
                                            Lambda event source
                                            mapping (batch 10,
                                            ReportBatchItemFailures)
                                                   |
                                                   v
                                            Go Lambda (this repo)
                                            - unwrap EventBridge
                                              envelope -> CloudTrail
                                              detail
                                            - resolve source
                                              account (recipientAccountId,
                                              else userIdentity.accountId)
                                              and region (awsRegion)
                                            - allowlist check via
                                              ACCOUNT_ENV_MAPPING
                                            - STS AssumeRole into the
                                              source account (cached)
                                            - read existing tags,
                                              compute missing tags,
                                              write only the diff
                                            - per-record outcome ->
                                              BatchItemFailures

EventBridge rule pattern (source module):

    detail-type: "AWS API Call via CloudTrail"
    source: aws.ec2, aws.rds
    detail.eventSource: ec2.amazonaws.com, rds.amazonaws.com
    detail.eventName: RunInstances, CreateVolume, CreateDBInstance
    detail.errorCode: does not exist  (failed API calls have no resource)

CloudTrail -> EventBridge delivery itself (trail / event data store
configuration) is an AWS account setting and is not managed by this
repository; the source module assumes CloudTrail API events are already
arriving on the account's default event bus.

Tag policy
----------

Required tags, computed per event:

  environment  from the account mapping (ACCOUNT_ENV_MAPPING:
               account ID -> dev | qa | prod). Only those three values
               are accepted; unmapped accounts are rejected and their
               records fail (they land in the DLQ after redrive).
  managedby    configured value (default "tag-compliance").
  createdby    derived from the CloudTrail caller: userIdentity.arn when
               present, else userIdentity.principalId, else
               "account:<accountId>". For assumed-role callers the ARN
               (arn:aws:sts::<acct>:assumed-role/<role>/<session>) or
               "<role>:<session>" principalId identifies the session.

Preservation and conflicts:

  - Existing non-empty tags are preserved exactly. Only missing (or
    empty) required tags are written.
  - If an existing environment tag disagrees with the account mapping,
    that is a conflict: the existing value is preserved, a structured
    "tag conflict preserved" warning is logged, and the record still
    succeeds (the resource was not created by this pipeline, and
    silently rewriting a human-set environment would be worse than
    reporting it). Operators reconcile conflicts from the logs.
  - Dry-run CloudTrail events (requestParameters.dryRun = true) and
    Auto Scaling managed instances (aws:autoscaling:* tag on the
    instance item) are skipped with no AWS calls. ASG skip is
    per-instance: a mixed RunInstances batch tags the non-ASG
    instances and skips the ASG ones.

Per-operation handling:

  EC2 RunInstances   every item in responseElements.instancesSet.items
                     is tagged individually (multi-instance launches).
  EBS CreateVolume   responseElements.volumeId is tagged via EC2
                     CreateTags.
  RDS CreateDBInstance
                     responseElements.dBInstanceIdentifier is resolved
                     to an ARN via DescribeDBInstances, existing tags
                     are read from the same call, then
                     AddTagsToResource writes only the diff.

Dry-run (default)

  DRY_RUN defaults to true in code and in Terraform. In dry-run mode
  the Lambda reads existing tags, computes the diff, and logs
  "dry-run: would tag ..." with the planned tags — but makes no
  CreateTags / AddTagsToResource calls. Flip DRY_RUN=false only after
  inspecting dry-run logs for a representative period.

Reliability semantics
---------------------

Partial batch failures: the event source mapping is configured with
function_response_types = ["ReportBatchItemFailures"]. The Lambda
returns {"batchItemFailures":[{"itemIdentifier":"<messageId>"}, ...]}
for exactly the records that failed; successful records are deleted
from the queue. A per-record error never aborts the rest of the batch.

Retries inside the handler: each AWS API call (AssumeRole, EC2
Describe/CreateTags, RDS Describe/AddTagsToResource) is retried up to
MAX_ATTEMPTS (default 4) with exponential backoff and full jitter,
only for retryable errors:

  retryable:     Throttling / Throttled / RequestLimitExceeded /
                 TooManyRequests, ServiceUnavailable, InternalError,
                 RequestTimeout, and NotFound codes
                 (InvalidInstanceID.NotFound, InvalidVolume.NotFound,
                 DBInstanceNotFound, ...) — a resource created seconds
                 ago may not be visible to Describe yet.
  not retryable: AccessDenied, ValidationError, malformed messages,
                 unallowlisted accounts, unsupported events, missing
                 caller identity.

Context cancellation aborts in-flight retries and stops new records;
a batch cancelled before any record ran returns an error so the whole
batch is retried rather than partially deleted.

Duplicates: CloudTrail delivery and SQS redelivery can both duplicate
an event. Duplicate event IDs within one batch are processed once;
redelivery across invocations is a no-op because already-tagged
resources produce an empty diff. No separate dedup table is used —
idempotency comes from read-before-write.

Concurrency: records are processed with a semaphore of
MAX_CONCURRENCY (default 5) in-handler, and the event source mapping
has its own maximum_concurrency (default 5 concurrent invocations).
Lambda timeout (60s) is below the queue visibility timeout (180s), so
a timed-out invocation is not redelivered while still running.

DLQ and redrive: after queue_max_receive_count (default 3) unsuccessful
receives, a message moves to the DLQ (14-day retention). That covers
poison messages (malformed bodies, unsupported events), persistently
missing resources, and access-denied configuration errors — all of
which are visible in the DLQ and in logs instead of being silently
dropped. The DLQ has an alarm on ApproximateNumberOfMessagesVisible > 0.

Structured logs: JSON via log/slog with fields such as event_id,
message_id, source_account, region, resource_type, resource_id,
dry_run, add, and conflict. Batch summaries log records/failures.

IAM (least privilege)
---------------------

Central Lambda execution role: sqs:ReceiveMessage/DeleteMessage/
GetQueueAttributes/ChangeMessageVisibility on its own queue only,
logs on its own log group, and sts:AssumeRole only on the allowlisted
source role ARNs (derived per account from role_name, or from an
explicit role_arn_mapping).

Source-account role (created by the source module): trusted only by
the central account (optional sts:ExternalId). Permissions:
ec2:DescribeInstances, ec2:DescribeVolumes, ec2:CreateTags scoped to
instance/* and volume/* in that account+region; rds:DescribeDBInstances
(on "*", the API does not support resource scoping for it) and
rds:AddTagsToResource / RemoveTagsFromResource on db:* in that
account+region.

Queue policy (central): SendMessage is allowed only to the
events.amazonaws.com service principal, with ArnEquals
aws:SourceArn = the source accounts' default event buses and
StringEquals aws:SourceAccount = the source account IDs. The Lambda
role gets its own statement for queue management.

Layout
------

  cmd/lambda/main.go            Lambda entrypoint (aws-lambda-go)
  internal/config/              env-based config, validation, allowlist
  internal/eventparse/          EventBridge envelope / CloudTrail parsing
  internal/tags/                desired-tag computation, diff, conflicts
  internal/processor/           batch processing, concurrency, retries,
                                partial-failure reporting
  internal/awsclients/          AWS SDK v2 EC2/RDS/STS clients,
                                assumed-credential cache
  fixtures/                     realistic EventBridge/SQS payloads
  scripts/build.sh              builds build/lambda.zip (arm64 bootstrap)
  terraform/modules/tag-compliance-central/
                                queue + DLQ, Lambda, event source
                                mapping, IAM, alarms
  terraform/modules/tag-compliance-source/
                                cross-account role + EventBridge rule
  terraform/examples/complete/  central + dev/qa/prod source accounts

Build, test, and validate (local only)
--------------------------------------

  gofmt -l .                      # formatting
  go vet ./...
  go test -race ./...
  scripts/build.sh                # build/lambda.zip (no AWS contact)
  terraform fmt -recursive terraform
  terraform -chdir=terraform/modules/tag-compliance-central init -backend=false
  terraform -chdir=terraform/modules/tag-compliance-central validate
  (same for tag-compliance-source and terraform/examples/complete)

Deployment (operator steps, not performed here)
-----------------------------------------------

  1. Configure CloudTrail in each source account to deliver API events
     to EventBridge (default event bus).
  2. Build: scripts/build.sh
  3. Copy terraform/examples/complete/terraform.tfvars.example to
     terraform.tfvars, set real account IDs, keep dry_run = true.
  4. Configure provider credentials for the central account and each
     source account (profiles / SSO), then terraform init, plan,
     apply — with a remote encrypted state backend configured first.
  5. Watch dry-run logs for a representative period; fix any
     allowlist or conflict issues.
  6. Set dry_run = false and apply. Verify tags on newly created
     resources; keep the DLQ alarm watched.

Limitations
-----------

  - Only three operations are handled: EC2 RunInstances, EBS
    CreateVolume, RDS CreateDBInstance. Other resources (EC2
    Spot, RDS clusters, Aurora, ElastiCache, ...) are not tagged.
  - ASG detection relies on the aws:autoscaling:* tag present on the
    instance item in the CloudTrail response. If a launch template
    suppresses that tag, the instance will be tagged by this pipeline.
  - environment conflicts are reported, not auto-corrected (see Tag
    policy). If your policy requires mapping enforcement, add a
    periodic audit (e.g. AWS Config conformance) on top.
  - NotFound is retried in-handler and then reported as a batch-item
    failure; after maxReceiveCount it dead-letters. A resource deleted
    before the event is processed will dead-letter — by design, so it
    is visible rather than silently ignored.
  - RDS tagging uses AddTagsToResource after DescribeDBInstances;
    there is a small eventual-consistency window after
    CreateDBInstance, handled by the retryable NotFound classification.
  - The Lambda assumes one role per source account with a fixed
    session name; assumed credentials are cached in memory per warm
    container (refreshed 5 minutes before expiry). Cold containers
    assume again.
  - The example uses provider aliases for source accounts; a
    for_each module cannot select a provider alias dynamically, so
    each source account has an explicit module block.
  - Queue policy admits events from the source accounts' *default*
    event buses only. A non-default bus requires updating
    source_accounts / the policy condition.

Operational recovery
--------------------

  - DLQ messages: inspect the SQS DLQ (body is the original
    EventBridge envelope). Classify by log correlation (message_id /
    event_id):
      * malformed or unsupported event: fix the source rule filter or
        drop the message deliberately (DeleteMessage) after recording
        why.
      * missing resource / eventually consistent: the resource may
        exist by now — redrive the DLQ message to the main queue
        (SQS StartMessageMoveTask or a manual SendMessage) and let the
        Lambda retry it.
      * access denied: fix the source role trust/policy or the
        central AssumeRole grant, then redrive.
      * unallowlisted account: add the account to
        account_env_mapping (and source_accounts for the queue
        policy), apply, then redrive.
  - Duplicate tag writes are safe: reprocessing is idempotent.
  - If the Lambda is misbehaving in write mode, flip DRY_RUN=true
    and apply; already-written tags are not removed (the pipeline
    never deletes tags).
  - Alarms: DLQ depth > 0, queue oldest-message age > 600s, Lambda
    Errors > 0, Lambda Throttles > 0. Treat DLQ growth as an
    incident, not noise.
