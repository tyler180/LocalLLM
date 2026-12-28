AWS Multi-Account Tag Compliance Pipeline
==========================================

A Go Lambda (AWS SDK v2) that tags resources created by CloudTrail API
calls, delivered through EventBridge to SQS. Runs in a central account,
assumes an allowlisted role in each source account, and enforces three
required tags on every created resource:

    environment   derived from a configurable account -> dev|qa|prod map
    managedby     configurable (default: tag-compliance)
    createdby     derived from the CloudTrail caller (see below)

Handled event types
-------------------
  * EC2 RunInstances      - all instances in responseElements (falls back
                            to requestParameters), so multi-instance
                            launches are tagged completely.
  * EC2 CreateVolume      - volumeId from responseElements.volume, falling
                            back to requestParameters.
  * RDS CreateDBInstance  - dbInstanceIdentifier from
                            responseElements.dbInstance, falling back to
                            requestParameters. RDS is tagged via
                            AddTagsToResource with the constructed ARN
                            arn:aws:rds:<region>:<account>:db:<identifier>.

createdby derivation
--------------------
From detail.userIdentity, preferring the ARN:

  * AssumedRole callers produce the STS ARN, e.g.
    arn:aws:sts::111122223333:assumed-role/CIRole/ci-session-42, which
    uniquely identifies role + session. Falls back to principalId.
  * IAMUser callers produce their IAM ARN (falling back to userName).
  * AWSService callers produce the service name / principalId.

If no caller identity can be derived the event is skipped (consumed),
never tagged with a guessed value.

Architecture
------------
  Source account(s)                          Central account
  ----------------                           ----------------
  CloudTrail (EC2/RDS API calls)
      |
      v
  EventBridge rule (source module)           SQS queue (main)
      |  eventSource + eventName filter          |  redrive -> DLQ
      v                                          v
  SQS SendMessage (queue policy:          Lambda event source mapping
      only these rule ARNs)                    (ReportBatchItemFailures,
                                              batch_size, max concurrency 5)
                                                  |
                                                  v
                                       Go Lambda (provided.al2023)
                                       - parse + dedup within batch
                                       - env-map / allowlist checks
                                       - assume role in source account
                                       - read existing tags, add only
                                         missing required tags
                                       - structured JSON logs (slog)

Terraform is split into two reusable modules because EventBridge rules
and the assumable role must live in the source account, while the queue,
DLQ, Lambda and alarms live centrally:

  terraform/modules/central   queue, DLQ + redrive, queue policy,
                              Lambda + event source mapping, IAM,
                              CloudWatch alarms
  terraform/modules/source    EventBridge rules + targets, cross-account
                              role (trust pinned to the central Lambda
                              role ARN) and its policy
  terraform/examples/basic    one central + one source account wiring

Deployment (two-phase, because of the cross-references)
--------------------------------------------------------
  1. Build the Lambda zip (local only, no AWS calls):

         ./scripts/build.sh          # build/tag-compliance.zip

  2. Deploy the central module (queue, DLQ, Lambda). The queue policy is
     not yet attached (source_rule_arns = []).
  3. Deploy the source module in each source account, passing the central
     queue ARN and central Lambda role ARN. Note the rule ARNs and the
     TagComplianceRole ARN.
  4. Re-apply the central module with:
       account_environment_map = { "<source>": "dev|qa|prod", ... }
       cross_account_roles     = { "<source>": "arn:aws:iam::<source>:role/TagComplianceRole", ... }
       source_rule_arns        = [ <rule ARNs from step 3> ]
     This attaches the queue policy and wires the Lambda's environment.
  5. Start in dry-run (the default). Watch the Lambda logs: dry-run
     entries report what *would* be tagged. Then set dry_run = false
     and re-apply. Never flip to write mode without reviewing dry-run
     output for at least one real batch.

Configuration (Lambda environment, set by Terraform)
----------------------------------------------------
  DRY_RUN=true|false          default true. Dry-run computes desired tags
                              and logs them but makes no mutating call.
  MANAGEDBY=<string>          default tag-compliance
  ACCOUNT_ENV_MAP=<JSON>      {"111122223333": "dev", ...}
  CROSS_ACCOUNT_ROLES=<JSON>  {"111122223333": "arn:aws:iam::...:role/...", ...}
  MAX_CONCURRENCY=<int>       default 5, clamped to [1,10]

Accounts missing from ACCOUNT_ENV_MAP are skipped: the environment is
unknowable, so tagging would be a guess. Accounts missing from
CROSS_ACCOUNT_ROLES are skipped: the allowlist is the cross-account
trust boundary, and the tagger factory refuses them in code as well as
in IAM.

Tagging rules
-------------
  * Preserve existing valid tags: a required key that already exists is
    never overwritten. If the existing value differs from the desired
    value (e.g. environment=prod on an account mapped to dev), the
    existing value is kept and a conflict is logged with the preserved
    value. Only missing keys are added.
  * Auto Scaling managed instances are skipped, detected two ways: the
    CloudTrail caller is the autoscaling service, or the instance carries
    the aws:autoscaling:groupName tag (checked via DescribeInstances).
  * Tagging is idempotent: reprocessing an event finds the tags already
    present and makes no further API mutation.

Retry and failure semantics
---------------------------
The Lambda uses ReportBatchItemFailures. A record is reported as failed
only when retrying could help:

  Retryable (batch-item failure -> SQS redelivers):
    - throttling (ThrottlingException, RequestLimitExceeded,
      TooManyRequestsException, ServiceUnavailable, ...) and other
      transient API errors, plus unknown API errors (redriven, bounded
      by the DLQ).
    - context cancellation / deadline during processing.

  Consumed (success, no redrive — retrying cannot change the outcome):
    - malformed messages (bad JSON, missing detail, unknown eventName,
      no resource IDs, no caller)
    - unmapped or non-allowlisted accounts
    - Auto Scaling instances
    - tag conflicts (preserved, logged)
    - resources that no longer exist (NotFound) — e.g. a volume deleted
      between the CloudTrail event and processing

After max_receive_count (default 3) receives, SQS moves a message to the
DLQ (14-day retention) and the ApproximateNumberOfMessagesVisible alarm
fires. Redelivery is safe: already-tagged resources are no-ops, and
duplicate delivery of the same CloudTrail eventID within one batch is
processed once (later copies are consumed). Duplicates across batches
are absorbed by idempotent tagging.

Concurrency and cancellation
----------------------------
Records in a batch are processed concurrently with a semaphore bounded
by MAX_CONCURRENCY (default 5), and the event source mapping sets
scaling_config.maximum_concurrency = 5 as a second bound. Workers check
context cancellation while waiting for a slot and before each resource;
a cancelled context fails the batch item rather than silently dropping
it. Logs are structured JSON (slog) with message_id, event_id, account,
region, resource kind/id and outcome.

IAM / least privilege
---------------------
  * Lambda role: logs for its own log group only; sqs:ReceiveMessage /
    DeleteMessage / GetQueueAttributes on its queue only; sts:AssumeRole
    only on the allowlisted role ARNs.
  * Source role: ec2:DescribeInstances, ec2:DescribeVolumes,
    ec2:CreateTags, rds:ListTagsForResource, rds:AddTagsToResource.
    Resource is * because CreateTags / AddTagsToResource do not support
    resource-level permissions for arbitrary identifiers; the guardrail
    is the narrow action list and the trust pinned to the central
    Lambda role ARN (aws:PrincipalArn condition).
  * Queue policy: events.amazonaws.com may SendMessage only with
    aws:SourceArn in the deployed source rule ARNs.

Limitations (read before relying on this)
-----------------------------------------
  * EventBridge only forwards events CloudTrail recorded. If CloudTrail
    data events / management-event logging is not enabled in a source
    account, nothing arrives. EventBridge delivery is at-least-once and
    can lag; the pipeline is eventually consistent, not synchronous.
  * Tagging happens after creation, so a resource is untagged for a
    window. Do not use this for security gating at creation time.
  * Only EC2 instances, EBS volumes and RDS DB instances are handled.
    Other resource types (clusters, S3 buckets, etc.) are out of scope.
  * RDS tagging uses the identifier from the event. If a DB instance is
    renamed after creation, later events (not handled here) are not
    reconciled. The RDS ARN is constructed, not read from the event.
  * environment is a static account mapping. Accounts that host more
    than one environment need separate accounts or a different key.
  * The source role's Resource:* policy is a known least-privilege gap
    (see above). Do not add broader actions (e.g. ec2:* ) to fix
    unrelated failures.
  * This project was developed and tested locally only. No live AWS
    account was used; deployment is exercised only via
    terraform init -backend=false / validate, not plan/apply.

Operational recovery
--------------------
  * DLQ has messages: inspect with the Lambda logs (message_id, event_id,
    error). Throttling bursts usually clear themselves; a persistent
    DLQ usually means a bad account mapping, a missing role, or a
    permission gap in the source role. Fix the cause, then replay DLQ
    messages back to the main queue (SQS redrive) — replay is safe
    because tagging is idempotent.
  * Tag conflicts: they are preserved on purpose. Decide which value is
    authoritative, fix the mapping or the resource, then re-tag
    manually. The pipeline will not "correct" existing tags.
  * Missing / deleted resources are consumed and logged as not-found;
    no action needed.
  * Dry-run logs are the pre-flight check: run with dry_run=true in a
    new account first and review environment/createdby values before
    enabling writes.

Local development and checks
-----------------------------
No AWS credentials are needed for any check:

    gofmt -l cmd internal        # formatting
    go vet ./...
    go test -race ./...          # offline unit tests, fake taggers only
    terraform fmt -recursive terraform
    terraform -chdir=terraform/examples/basic init -backend=false
    terraform -chdir=terraform/examples/basic validate
    ./scripts/build.sh           # Lambda zip (linux/arm64, provided.al2023)

Tests cover: EC2 multi-instance parsing, EBS/RDS parsing, assumed-role
createdby derivation, Auto Scaling skipping, dry-run non-mutation,
conflict preservation, unmapped / non-allowlisted skipping, not-found
consumption, throttling -> batch-item failure, duplicate delivery in
one batch, mixed successful/failed batches, and the concurrency bound.
Fixtures live in fixtures/ and are parsed by the unit tests.

Layout
------
    cmd/lambda/main.go            entry point: config -> factory -> handler
    internal/config               env-based configuration, validation
    internal/events               CloudTrail / EventBridge parsing
    internal/tagging              policy, processor, error classification
    internal/handler              SQS batch handling, partial failures
    internal/awsclient            SDK v2 tagger (EC2/RDS, AssumeRole)
    fixtures/                     realistic CloudTrail event JSON
    terraform/modules/central     central queue / Lambda / alarms
    terraform/modules/source      source EventBridge rules / role
    terraform/examples/basic      concrete example
    scripts/build.sh              Lambda packaging
