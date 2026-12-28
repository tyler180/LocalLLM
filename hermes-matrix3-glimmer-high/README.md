Tag Compliance Pipeline
========================

CloudTrail API events for EC2 RunInstances, EBS CreateVolume and RDS
CreateDBInstance are filtered by EventBridge in each source account,
delivered to a central SQS queue, and processed by a Go Lambda (AWS SDK
v2) that tags the created resources. The Lambda runs in a central
account, assumes an allowlisted role in the source account, and tags
only resources in the account and region recorded on the event.

Required tags:

  environment  derived from a configurable account -> dev/qa/prod map
               (never taken from the event payload)
  managedby    configured (default: tag-compliance)
  createdby    derived from CloudTrail userIdentity, including assumed
               roles (assumed-role/<role>/<session>), IAM users, root,
               and AWS service callers (service:<name>)

Dry-run is the default (DRY_RUN=true). In dry-run mode the Lambda logs
what it would apply and makes no tag writes.

Architecture
------------

  Source account                          Central account
  ------------------                      ----------------
  CloudTrail (management events)          SQS queue (main)
      | EventBridge rule:                  | redrive -> DLQ
      | source aws.ec2/aws.rds,            v
      | detail-type "AWS API Call          Lambda event source mapping
      | via CloudTrail",                   (ReportBatchItemFailures,
      | eventName in                      | batch 10, window 5s,
      | [RunInstances, CreateVolume,       | max concurrency 5)
      | CreateDBInstance], errorCode       |
      | absent                             v
      v                            Go Lambda (provided.al2023, arm64)
  EventBridge target:                     - parse SQS -> EventBridge ->
    central SQS queue                     CloudTrail envelope
    (cross-account, via a source-         - skip ASG callers, failed
    account EventBridge role)             API calls, unmapped accounts
                                          - assume allowlisted role in
                                            source account
                                          - read existing tags, decide,
                                            apply only missing tags
                                          - return BatchItemFailures
                                            for retryable items only

Layout
------

  cmd/lambda/main.go          Lambda entry point (config from env vars)
  internal/config             Account->environment / role allowlist config
  internal/events             SQS / EventBridge / CloudTrail parsing
  internal/tags               Tag decision: preserve existing, report
                              conflicts, never overwrite managed keys
  internal/awsclients         AWS SDK v2 tagger + retryable/not-found
                              error classification
  internal/processor          Bounded-concurrency batch processor,
                              deduplication, partial-failure reporting
  fixtures/                   Realistic EventBridge/CloudTrail payloads
  infra/terraform/modules/
    tag-compliance-central    Queue, DLQ, Lambda, event source mapping,
                              least-privilege IAM, alarms
    tag-compliance-source     EventBridge rule + cross-account target
  infra/terraform/examples/complete
                              Three source accounts (dev/qa/prod) plus
                              the central account, with per-source
                              tagging roles
  scripts/build.sh            Builds dist/tag-compliance.zip (bootstrap)
  Makefile                    fmt / vet / test / build / terraform targets

Behaviour
---------

Handling rules, in order:

  1. Parse the SQS body as an EventBridge envelope (or bare CloudTrail
     event). Malformed messages (bad JSON, missing eventName, account,
     region, or event ID, or no extractable resource IDs) are consumed
     and logged, not retried: redelivery cannot fix them.
  2. Events with errorCode (failed API calls) are skipped.
  3. Auto Scaling callers are skipped: ASG-managed instances are
     lifecycle-managed and their tags are owned by the ASG.
  4. The source account must be in the environment mapping and have an
     allowlisted role, otherwise the message is consumed and logged
     (skipped_unmapped_account / skipped_no_allowlisted_role).
  5. createdby must be derivable from userIdentity; otherwise the
     message is consumed and logged.
  6. For every created resource (all instances from a multi-instance
     RunInstances, the volume, or the DB instance) the existing tags
     are read with the assumed role's credentials. Only missing managed
     keys are applied. If a managed key already exists with a different
     value, that is a conflict: the existing value is preserved and the
     conflict is logged; non-conflicting missing keys are still applied.
     Non-managed tags are never touched.
  7. A resource that no longer exists (NotFound) is consumed and logged
     (missing_resource), not retried.
  8. Retryable errors (throttling, 429/503/500, timeouts) from the
     read or write path report the SQS item as a BatchItemFailure, so
     only that message is redelivered. Other (permanent) errors are
     consumed and logged.
  9. Duplicate deliveries of the same CloudTrail event ID within a
     batch are processed once. Across batches, idempotency comes from
     re-reading existing tags: a second pass finds the tags already
     present and does nothing. This is at-least-once delivery with
     idempotent effects, not a deduplication store.
  10. Batches are processed with at most 5 goroutines (semaphore).
     The Lambda context is checked before starting work and while
     waiting for a slot; on cancellation, unstarted items are reported
     as failures so SQS redelivers them.

Retry semantics
---------------

  Outcome                         Reported as failure?  Redelivered?
  ------------------------------  ---------------------  ------------
  Tagged / dry-run / already      No                     No
    tagged / conflict / skip
  Malformed / missing resource /  No                     No
    unmapped / permanent error
  Throttling / 5xx / timeout      Yes (BatchItemFailure) Yes
  Whole-batch handler error       Yes (all items)        Yes (via SQS
                                                       visibility timeout)

SQS redrive moves a message to the DLQ after max_receive_count
(default 5) deliveries. The DLQ retains messages for 14 days
(dlq_retention_seconds). See Operational recovery below.

Structured logs are JSON (slog) with fields such as event_id, account,
region, event_name, resource_type, resource_id, outcome, dry_run,
applied / would_apply, and conflicts.

Build and local checks
----------------------

  gofmt -w ./cmd ./internal
  go vet ./...
  go test -race ./...
  terraform fmt -recursive infra/terraform
  cd infra/terraform/examples/complete
  terraform init -backend=false
  terraform validate

These checks make no AWS calls and read no credentials.

Building the Lambda artifact:

  scripts/build.sh arm64     # writes dist/tag-compliance.zip

Deployment (operator steps, not performed by this project)
-----------------------------------------------------------

  1. Build the zip: scripts/build.sh arm64
  2. Copy terraform.tfvars.example to terraform.tfvars and replace the
     placeholder account IDs. Set dry_run = true first.
  3. Configure a Terraform backend before applying (the example has
     none, deliberately).
  4. terraform plan, then apply, with credentials for the central
     account first, then each source account (the example uses four
     provider aliases).
  5. Create resources, watch Lambda logs for dry_run outcomes, confirm
     environment mapping and createdby derivation look right, then set
     dry_run = false and re-apply.

Limitations
-----------

  - Conflicting existing managed tags are preserved, not corrected.
    A wrong environment tag is reported as a conflict and left in
    place; an operator must fix it. This avoids silently overwriting
    operator-set audit tags, at the cost of non-auto-remediation.
  - Auto Scaling detection relies on userIdentity (type AWSService,
    serviceName autoscaling, or an autoscaling ARN/principal). A
    non-ASG call that somehow presents such an identity would be
    skipped; a misconfigured ASG identity might not be detected.
  - The assumed-role trust in the example grants the central account's
    root; it does not use an ExternalId. Add one if your security
    policy requires it.
  - Source-account tagging roles use Resource "*" for ec2/rds tag
    actions because CreateTags / AddTagsToResource do not support
    resource-level conditions that would scope them more tightly.
    The blast radius is limited to read/tag actions in that account.
  - No persistent deduplication store: duplicates across Lambda
    invocations are handled by re-reading tags, which costs extra
    Describe calls.
  - RDS tagging uses AddTagsToResource; if a DB instance is created
    before it is taggable, the first attempt may fail permanently or
    retryably depending on the error returned. Watch DLQ alarms.
  - Only the three event types above are handled; other resource
    creation (e.g. S3, Lambda) is out of scope.
  - The Lambda handler rebuilds config and clients on every
    invocation; this is simple and correct for a batch workload but
    is not a performance optimisation.

Operational recovery
--------------------

  DLQ alarm fires:
    1. Inspect DLQ messages: distinguish malformed (fix the rule or
       drop the message) from retryable (throttling / 5xx -- wait,
       then redrive) from permanent (missing resource, AccessDenied).
    2. Fix the cause (e.g. grant the assumed role the missing action,
       correct the account->environment mapping, or fix the EventBridge
       pattern) before redriving.
    3. Redrive by moving messages from the DLQ back to the main queue
       (aws sqs start-message-move-task, or a console action), then
       watch the main-queue age alarm.
    4. If messages keep failing for the same resource, check whether
       the resource was deleted or the tag API returned a permanent
       error; consume (delete) such messages deliberately, recording
       why in the runbook log.

  Queue age alarm fires:
    Check Lambda Errors / Throttles alarms and logs for outcome
    retryable_failure. Common causes: source-account role missing
    permissions, throttling on Describe/CreateTags, or a Lambda timeout
    shorter than the processing time. Increase visibility timeout only
    if the Lambda genuinely needs longer; fix permissions first.

  Dry-run stuck on:
    No tags are written. Confirm with a log query for outcome=dry_run
    before flipping DRY_RUN to false; after the flip, re-deliver any
    events from the dry-run window if those resources still need tags
    (they will be tagged on first live pass; already-tagged resources
    become no-ops).

  A wrong environment mapping was deployed:
    Existing resources keep their (wrong) environment tag because
    conflicts are preserved. Correct the mapping, then re-tag affected
    resources out of band, or delete the conflicting tag and let the
    next event (or a manual re-delivery) apply the correct value.
