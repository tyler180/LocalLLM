Tag Compliance Pipeline
=======================

A multi-account AWS tag compliance pipeline. CloudTrail API-call events
for resource creation are delivered by EventBridge to SQS, and a Go
Lambda (AWS SDK v2) reads the created resource, computes the required
tags, and writes only the tags that are missing or conflicting.

Supported create events:

  - EC2 RunInstances (including calls that create several instances)
  - EBS CreateVolume
  - RDS CreateDBInstance

Required tags:

  - environment: enforced from a configurable account-to-environment
    mapping (dev / qa / prod). An account with no mapping is skipped,
    never tagged with a guessed value.
  - managedby: a configurable constant (default "tag-compliance").
  - createdby: derived from the CloudTrail caller. IAM users use
    their userName; assumed-role callers use the STS session name
    (last segment of the caller ARN, e.g.
    arn:aws:sts::222222222222:assumed-role/DeployRole/deploy-session-7
    becomes "deploy-session-7"); AWSAccount/root callers use the
    account ID; anything else falls back to the caller ARN, then
    principalId, then account ID.

Architecture
------------

  CloudTrail (management events, per source account)
        |
        v  (EventBridge CloudTrail integration)
  EventBridge rule (event filtering)
        |  detail-type = "AWS API Call via CloudTrail",
        |  source in {aws.ec2, aws.rds},
        |  detail.eventName in {RunInstances, CreateVolume,
        |                       CreateDBInstance}
        v
  SQS main queue  --redrive after N failures-->  DLQ
        |
        v  Lambda event source mapping
          (ReportBatchItemFailures, batch_size 10,
           maximum_concurrency 5, reserved concurrency 5)
  Go Lambda
        |
        +-- same account: tag with the Lambda execution role
        +-- other account: STS AssumeRole, only for roles in the
            allowlisted role-ARN map; clients cached per
            (account, region) until the assumed credentials expire
        |
        v
  EC2 DescribeTags / CreateTags, RDS DescribeDBInstances /
  AddTagsToResource

The Lambda parses each SQS message (the full EventBridge envelope),
resolves the source account from detail.userIdentity.accountId
(falling back to the envelope account) and the region from
detail.awsRegion, extracts every created resource ID, and processes
records with at most five in flight. Within an invocation, duplicate
deliveries for the same resource are serialized on a per-resource
lock, so a duplicate arriving while the first delivery is in flight
sees the already-applied tags and becomes a no-op.

Tag decision rules
------------------

  - Preserve existing tags: only the three required keys are ever
    written, and only when their current value differs from the
    computed value. Unrelated tags (Name, cost-center, ...) are
    never touched and tags are never deleted.
  - Conflicts are reported: if a required key is present but differs
    (for example environment=prod on a dev-account resource), the
    Lambda logs a WARN with the existing and desired values and
    counts it in the batch summary, then overwrites it with the
    computed value (unless dry-run).
  - Auto Scaling managed instances are skipped, detected two ways:
    the caller identity (AutoScalingServiceRole / aws-service-role)
    or a TagSpecifications entry for aws:autoscaling:groupName at
    parse time, and then confirmed by checking the resource's own
    aws:autoscaling:groupName tag before writing.
  - Events whose CloudTrail call failed (errorCode present) created
    nothing and are skipped.
  - Malformed messages, unknown event names, and unmapped accounts
    are logged and dropped, not retried: re-delivering them cannot
    change the outcome.
  - Missing resources (NotFound from EC2/RDS) are recorded as
    missing and considered processed. A resource that is not yet
    visible to a describe call is treated the same way; see
    Limitations.
  - A cross-account resource whose account has no allowlisted role
    is skipped with an error log. The Lambda never assumes an
    arbitrary role.
  - Dry-run is the default (TAG_COMPLIANCE_DRY_RUN=true). In dry-run
    the Lambda computes and logs the would-be changes and makes no
    tagging API calls. Set dry_run = false only after verifying the
    would-be changes in CloudWatch logs.

Retry and partial batch failures
--------------------------------

The event source mapping is configured with
function_response_types = ["ReportBatchItemFailures"], so a record
only stays on the queue when the Lambda lists it in
BatchItemFailures. Everything else is deleted by the mapping.

  - Tagging calls (GetTags / ApplyTags) are retried only for
    throttling, 429, and 5xx/temporary AWS errors, up to
    MaxAttempts (default 4 total tries), with exponential backoff
    and full jitter, bounded by InitialBackoff (100ms) and
    MaxBackoff (5s). Context cancellation aborts retries immediately.
  - Permanent errors (AccessDenied, validation errors) are not
    retried in-process; the record is returned as a batch item
    failure so SQS redelivers it. After dlq_max_receive_count
    (default 5) failed deliveries the record moves to the DLQ.
  - Not-found and not-allowlisted outcomes are not batch failures.
  - A context cancellation (Lambda timeout / shutdown) marks
    not-yet-completed records as failures rather than dropping them.

Structured logs use slog JSON and carry message_id, event_id,
account, region, resource_type, resource_id, and event_name on
every decision log line.

Repository layout
-----------------

  cmd/tagcompliance/           Lambda entrypoint
  internal/config/             environment configuration, validation
  internal/eventparse/         EventBridge/CloudTrail event parsing
  internal/processor/          tagging decisions, batch processing
  internal/tagclient/          AWS SDK v2 EC2/RDS/STS boundary
  internal/retry/              retry classification and backoff
  internal/handler/            SQS event -> ReportBatchItemFailures
  fixtures/                    realistic EventBridge/SQS messages
  terraform/modules/tag-compliance/   reusable central-account module
  terraform/modules/cross-account-role/  role created in each source
                               account
  examples/basic/              concrete example wiring both modules
  scripts/build.sh             builds build/tag-compliance.zip

Local checks (no AWS access, no credentials read)
-------------------------------------------------

  gofmt -l ./cmd ./internal          # expect no output
  go vet ./...
  go test -race ./...
  terraform fmt -recursive .
  terraform init -backend=false -input=false && terraform validate
      (in each of terraform/modules/tag-compliance,
       terraform/modules/cross-account-role, examples/basic)

Go module dependencies are resolved from the local module cache in
this environment; no AWS API is ever called by the tests (all AWS
clients are fakes).

Build and deploy
----------------

1. Build the Lambda artifact:

     sh scripts/build.sh

   This produces build/tag-compliance.zip containing a linux/amd64
   `bootstrap` binary (provided.al2023).

2. Deploy the cross-account role in each source account, once per
   account, using terraform/modules/cross-account-role (run that
   module from a Terraform root in the source account, with
   trusted_account_id set to the central account). Record each
   resulting role ARN.

3. Deploy the pipeline in the central account, e.g. with
   examples/basic. Copy examples/basic/terraform.tfvars.example to
   terraform.tfvars, fill in real account IDs, the role ARNs from
   step 2, and keep dry_run = true for the first run:

     cd examples/basic
     terraform init
     terraform plan
     terraform apply

   The example uses local state and has no backend block on
   purpose; configure a remote backend before real use.

4. Verify dry-run behaviour in CloudWatch Logs (look for
   "dry-run: would apply tag changes"), then set dry_run = false and
   redeploy. The Lambda picks the new environment values up on its
   next invocation.

Note: the tag-compliance module reads the zip with
filebase64sha256(var.lambda_zip_path), so the zip must exist before
terraform plan. Building first (step 1) satisfies this.

Permissions
-----------

Central Lambda role (least privilege as expressible):

  - sqs:ReceiveMessage, DeleteMessage, GetQueueAttributes on the
    main queue only (never the DLQ).
  - logs:CreateLogGroup/CreateLogStream/PutLogEvents on its own
    log group.
  - ec2:DescribeTags, ec2:CreateTags and
    rds:DescribeDBInstances, rds:AddTagsToResource on "*". The
    resources being tagged are created by arbitrary callers ahead
    of time, so resource-level scoping is not expressible; the
    action set is read-and-tag only (no start/stop/delete).
  - sts:AssumeRole only on the allowlisted role ARNs.

The queue policy allows only events.amazonaws.com to send, and only
from this module's EventBridge rule (aws:SourceArn condition).

The cross-account role trusts only the central account's root and
can only DescribeTags/CreateTags (EC2) and
DescribeDBInstances/AddTagsToResource (RDS).

Alarms (SNS topic "<prefix>-alarms"):

  - DLQ ApproximateNumberOfMessagesVisible >= 1
  - main queue ApproximateAgeOfOldestMessage above a threshold
    (default 300s)
  - Lambda Errors >= 1
  - Lambda Throttles >= 1

Operational recovery
--------------------

  - DLQ alarm fires: inspect the DLQ messages to find which records
    failed and why (CloudWatch Logs for the Lambda, correlated by
    message_id). Fix the root cause (missing allowlisted role,
    missing environment mapping, permissions, throttling). Then
    redrive by moving messages from the DLQ back to the main queue
    (for example with the SQS console "Redrive" action). Do not
    redrive until the cause is fixed, or the records will fail
    again and return to the DLQ.
  - Queue backlog alarm: check Lambda Errors/Throttles alarms and
    the reserved concurrency. If the Lambda is throttled by
    reserved_concurrent_executions, raise maximum_concurrency
    (bounded to 5 in this design) or accept slower draining; the
    queue's visibility timeout (default 360s, at least 6x the
    Lambda timeout) prevents duplicate processing during retries.
  - A resource that was missed (event dropped, DLQ, or not yet
    visible at read time) can be tagged later by re-publishing a
    synthetic event is not supported; the practical recovery is to
    fix the pipeline and rely on future create events, or to run a
    one-off tagging job outside this pipeline for the affected
    resources. Tagging is idempotent, so reprocessing a record is
    safe.
  - Duplicate delivery is safe: desired-state checks make the
    second delivery a no-op, and per-resource locks serialize
    concurrent duplicates within an invocation.

Limitations
-----------

  - Only RunInstances, CreateVolume, and CreateDBInstance are
    handled. Other create paths (RunInstances via launch
    templates is included because it still produces RunInstances
    CloudTrail events; EC2-Classic, EMR, ElastiCache, etc. are not)
    are out of scope.
  - Auto Scaling detection is best-effort at event time. The
    caller/tag checks catch the common paths, but an instance
    launched by Auto Scaling whose tags are not yet visible when
    the Lambda reads it could be tagged. The mitigation is the
    second, tag-based check; the residual risk is documented
    because the pipeline cannot wait for eventual consistency.
  - Not-found resources are dropped, not retried. If a resource is
    genuinely missing at read time because of propagation delay,
    it will not be tagged by a later automatic retry.
  - In-memory duplicate serialization only covers one Lambda
    invocation/container. Cross-invocation duplicates rely on
    idempotent desired-state checks, which is correct but may make
    a second, redundant CreateTags call in rare races.
  - EC2/RDS permissions use Resource "*" (see Permissions above).
  - The environment mapping is baked into the Lambda environment
    variables at deploy time; changing it requires a redeploy.
    Accounts added later need a mapping and (if cross-account) an
    allowlisted role before their resources will be tagged.
  - RDS tagging uses the DBInstance ARN resolved at apply time;
    a database still in "creating" state at that moment may not
    yet accept tags, in which case the record fails and is retried
    by SQS redelivery.
  - Tests are fully offline with fake AWS clients. Terraform is
    validated with init -backend=false; no apply was performed in
    this repository's development environment.
