AWS Multi-Account Tag Compliance Pipeline

Architecture

  CloudTrail (API events, management events enabled) -> EventBridge rule
  (detail-type "AWS API Call via CloudTrail"; source aws.ec2/aws.rds;
  eventName RunInstances / CreateVolume / CreateDBInstance; errorCode
  absent) -> SQS queue (visibility timeout = 6x Lambda timeout; DLQ with
  redrive maxReceiveCount) -> Lambda event source mapping
  (function_response_types = ["ReportBatchItemFailures"], batch 10,
  window 5s) -> Go Lambda (AWS SDK v2) -> AssumeRole into an allowlisted
  role in the source account/region -> EC2 CreateTags / RDS
  AddTagsToResource.

  The Lambda enforces, per resource:
    environment : derived ONLY from the configurable account->env mapping
                  (dev/qa/prod). Unknown account or invalid env => record
                  fails (partial batch failure, then DLQ after retries).
    managedby   : configured MANAGED_BY value.
    createdby   : derived from CloudTrail userIdentity; for AssumedRole
                  the session issuer (the human/role that assumed the
                  role), otherwise the IAM user ARN/name.
  Existing valid tags are preserved: if a required key already exists
  with a different value it is NOT overwritten; a structured "tag
  conflict preserved" warning is logged. Auto Scaling managed instances
  (aws:autoscaling:groupName present) are skipped. DRY_RUN defaults to
  true (logs what would be applied, writes nothing); set DRY_RUN=false
  only after observing dry-run logs. Multi-instance RunInstances are all
  processed; CreateVolume uses responseElements.volumeId; CreateDBInstance
  uses responseElements.dbInstanceIdentifier.

  Processing is bounded to 5 concurrent records (semaphore), respects
  context cancellation, retries only throttling errors with exponential
  backoff (1x, 2x, 4x ... capped by MaxRetries), treats NotFound as
  permanent (ack, no retry), and de-duplicates duplicate deliveries by
  eventID+resource in-process; re-application is also safe because
  already-compliant resources get no writes. Malformed messages fail
  the record (they will redrive then land in the DLQ). Failed records
  are reported via BatchItemFailures so successful records in the same
  batch are still deleted from the queue.

  IAM is least privilege: the Lambda role can Receive/Delete/GetQueueAttributes
  on its queue, DescribeInstances/DescribeVolumes/CreateTags (EC2) and
  ListTagsForResource/AddTagsToResource (RDS) on "*", and sts:AssumeRole
  only into the allowlisted roles. The queue policy allows EventBridge
  (SourceArn condition) to send and only the Lambda role to poll.
  Alarms: DLQ depth > 0, Lambda errors > 0, oldest-message age > 300s.

Deployment (not performed in this local build)

  1. Enable CloudTrail management events in every source account and
     confirm EventBridge is receiving "AWS API Call via CloudTrail"
     events (this requires CloudTrail event data sharing / the account
     to be in an organization with event bus routing, or a local
     EventBridge rule in each account forwarding to the central queue).
  2. Create the TagCompliance role in each target account, trusted by
     the central Lambda account/role, with ec2:Describe*/CreateTags and
     rds:ListTagsForResource/AddTagsToResource.
  3. sh scripts/build.sh build/tag-compliance.zip
     cd terraform/examples/basic && terraform init && terraform plan
     (review) && terraform apply
  4. Observe dry-run logs, then set dry_run = false and re-apply.

Operational recovery

  - DLQ non-empty: inspect the message body. Malformed / unknown-account
    messages are permanent until config is fixed; fix the mapping or
    role allowlist, then move messages back with SQS redrive or
    re-send via a script (do not just delete: check whether tagging was
    partially applied - re-running is safe because existing tags are
    preserved and compliant resources are no-ops).
  - Throttling bursts: the handler retries in-process; persistent
    throttling surfaces as Lambda errors / oldest-message age alarms.
    Lower batch_size or add a retry queue if needed.
  - Missing resources (deleted before processing): acked, logged at
    INFO - no action needed.

Limitations

  - Tagging happens after the create API returns; a brief window exists
    where a resource is untagged. Events are not guaranteed ordered;
    duplicates are handled by in-process dedup plus idempotent
    re-application, not by a durable store.
  - EventBridge/SQS delivery is at-least-once; the DLQ captures
    permanently failing records only after maxReceiveCount.
  - EC2/RDS tagging permissions use Resource "*" because these APIs do
    not support resource-level conditions for tagging; the allowlist
    and account mapping are the enforcement boundary.
  - The handler assumes the AssumeRole role exists in target accounts;
    this repo does not create target-account roles.
  - Tests are fully offline (fake EC2/RDS clients, fixtures in
    fixtures/). No AWS credentials were read and no live AWS API was
    called while building this project.

Layout

  cmd/lambda/main.go            SDK v2 clients + Lambda handler
  internal/tagging/             parsing, processor, retry, partial failures
  internal/tagging/*_test.go    offline unit tests (race detector)
  fixtures/*.json               realistic EventBridge-wrapped CloudTrail events
  terraform/modules/tag-compliance/  reusable module
  terraform/examples/basic/     concrete example (dry_run = true)
  scripts/build.sh              builds build/tag-compliance.zip
