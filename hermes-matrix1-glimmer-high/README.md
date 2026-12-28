AWS multi-account tag compliance pipeline
==========================================

A CloudTrail API event is turned into tags on the resource it created,
in the account and region where it was created, by a Go Lambda reading
from SQS. This repository contains the Lambda, the reusable Terraform
that wires CloudTrail -> EventBridge -> SQS -> Lambda, and a concrete
example. Everything here is built and tested locally; no AWS API is
called, no credential is read, and nothing is deployed by the test
suite.

How it works
------------

1. CloudTrail delivers management API events to EventBridge in each
   workload account.
2. An EventBridge rule (terraform/modules/tag-compliance) filters to
   exactly three event names: RunInstances (ec2), CreateVolume (ec2),
   and CreateDBInstance (rds). Nothing else reaches the queue.
3. The rule targets an SQS queue. The queue has a DLQ with a redrive
   policy (maxReceiveCount, default 3): a message that fails that many
   times moves to the DLQ instead of looping forever.
4. An SQS event source mapping invokes the Go Lambda with
   ReportBatchItemFailures. Only failed records are returned to SQS for
   redelivery; successful records in the same batch are deleted.
5. The Lambda parses each message, resolves the source account and
   region from the CloudTrail record (recipientAccountId / awsRegion,
   falling back to the EventBridge envelope), derives createdby from
   userIdentity (for AssumedRole callers, the sessionIssuer role ARN;
   otherwise the caller ARN, principalId, or accountId), looks up the
   environment for the source account in a configurable dev/qa/prod
   mapping, and assumes the allowlisted role for that account before
   reading and writing tags in that account/region.

Tag rules
---------

- environment is enforced from the account mapping. An account not in
  the mapping is a per-record failure (it redrives, then DLQs, and the
  DLQ alarm fires) rather than being silently mis-tagged.
- managedby (from MANAGED_BY) and createdby (derived as above) are
  required on every resource.
- Existing tags are preserved. If a managed key already exists with a
  different value, that is a conflict: it is logged as a structured
  "tag conflicts preserved existing values" record and the existing
  value is kept; the other missing managed keys are still applied.
  Unmanaged tags are never touched.
- EC2 instances carrying aws:autoscaling:groupName are Auto Scaling
  managed and are skipped successfully.
- Dry-run is the default (DRY_RUN=true, and the Terraform default). In
  dry-run the Lambda reads current tags and logs exactly what it would
  apply, but performs no writes. Enforcement is opt-in.

Failure, retry and duplicate semantics
--------------------------------------

- Duplicates: SQS and EventBridge can deliver the same event twice. The
  processor dedups on the EventBridge event id within a warm container
  (concurrent duplicates wait for the first attempt; if it succeeded
  they are successes with no re-tagging, if it failed they re-attempt).
  Independently, the tag-diff check makes reprocessing idempotent: an
  already-compliant resource produces no write.
- Throttling and transient 5xx errors on tag reads/writes are retried
  with exponential backoff and jitter (MAX_ATTEMPTS, default 4;
  BASE_BACKOFF_MS, default 100), bounded by the invocation context.
  Permanent errors (AccessDenied, validation) are not retried.
- A resource that no longer exists at tag time (NotFound on read) is a
  terminal skip: logged at warn, counted as success, not retried.
- Malformed messages, unsupported events, missing account/region,
  unknown accounts and missing allowlisted roles are per-record
  failures, reported via BatchItemFailures, redriven, and finally
  DLQ'd. A single bad record never fails a whole batch.
- Concurrency is bounded to five in two places: the processor runs at
  most 5 records in parallel (MAX_CONCURRENCY), and the event source
  mapping sets maximum_concurrency = 5. Records not yet started when
  the context is cancelled are reported as failures so SQS redelivers
  them instead of deleting work that never ran.
- Logs are structured JSON (slog) with event_id, message_id,
  event_name, resource_type, resource_id, source_account, region,
  assumed_role, dry_run, applied/would_apply and conflicts. Message
  bodies and credentials are never logged.

Security
--------

- The Lambda execution role can only: write logs, receive/delete on the
  one queue, and AssumeRole for exactly the configured trusted role
  ARNs. It has no EC2/RDS permissions; tagging is done with the
  assumed role's credentials in the workload account.
- The cross-account role (terraform/modules/cross-account-role) trusts
  only the central Lambda role ARN (with a SourceAccount condition) and
  grants only DescribeInstances/DescribeVolumes/CreateTags and
  DescribeDBInstances/ListTagsForResource/AddTagsToResource. EC2/RDS
  tagging reads cannot be scoped to specific resources in AWS, so those
  grants use Resource = "*"; the trust policy is the real boundary.
- The SQS queue policy allows only the EventBridge service principal
  sending from the tagging rule's ARN. The event bus policy (when
  source_account_ids is set) allows PutEvents only from those accounts.

Layout
------

  cmd/lambda/main.go            Lambda entrypoint (aws-lambda-go)
  internal/events               CloudTrail/EventBridge parsing, createdby
  internal/config               Env configuration and validation
  internal/processor            Tagging logic: dedup, retries, conflicts
  internal/clients              AWS SDK v2 taggers + role assumption
  internal/handler              SQS event -> processor -> BatchItemFailures
  fixtures/                     Realistic EventBridge/CloudTrail events
  terraform/modules/tag-compliance     Central account: rule, queue, DLQ,
                                       Lambda, event source mapping, alarms
  terraform/modules/cross-account-role Workload account tagging role
  terraform/examples/basic      Concrete example wiring both modules
  scripts/build.sh              Builds build/tag-compliance.zip

Build, test and deploy
----------------------

Local verification (no AWS access):

  gofmt -l .            # should print nothing
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform -chdir=terraform/examples/basic init -backend=false
  terraform -chdir=terraform/examples/basic validate

Build the Lambda artifact:

  scripts/build.sh            # arm64, or: scripts/build.sh amd64

Deploy (operator action, not part of local verification):

  cd terraform/examples/basic
  terraform init
  terraform plan
  terraform apply

Then, in each workload account: enable CloudTrail management events,
deploy the cross-account role module, and share the central event bus
(or forward events to the central SQS queue). Start with dry_run=true,
inspect the Lambda logs for "dry-run: would apply tags", and only then
set dry_run=false.

Limitations
-----------

- Cross-account EventBridge delivery: CloudTrail -> EventBridge is
  per-account. Cross-account event-bus sharing is supported via
  source_account_ids, but the module does not create CloudTrail
  configuration in workload accounts; that is an operator step. If
  sharing is unavailable, forward from each account's own rule to the
  central queue and widen the queue policy accordingly.
- Only the three named create calls are handled. Updates, deletes,
  tag-on-launch policies, and other services (Lambda, S3, ...) are out
  of scope.
- environment/managedby/createdby conflicts are preserved, not
  corrected. If a resource was created with a wrong environment tag,
  this pipeline will not fix it; that needs a separate remediation job.
- Dedup is in-memory per warm container; durable protection against
  double-tagging comes from the tag-diff check, not from the dedup map.
- RDS tagging uses ListTagsForResource/AddTagsToResource via the
  DBInstance ARN; a DB instance that is still "creating" at event time
  may not be taggable yet and will be reported as a failure and
  redriven (up to maxReceiveCount, then DLQ).
- Tag values are limited by AWS tag rules (keys/values length, no
  aws: prefix for user tags). createdby values that are session ARNs
  are long but within limits; operators should prefer role ARNs.

Operational recovery
--------------------

- DLQ depth alarm fires: inspect the DLQ messages. Malformed events and
  unknown accounts are configuration problems (fix the mapping or the
  EventBridge filter), not transient errors: do not blindly redrive
  them. Redrive only after fixing the cause, then monitor.
- Lambda errors alarm fires: check CloudWatch Logs for the failing
  resource/account. Common causes: a trusted role was removed, a
  workload role policy was changed, or a resource type the taggers
  cannot read yet (see RDS "creating" above).
- SQS age alarm fires: the Lambda is falling behind or invocations are
  timing out. Check timeouts, batch size, and assumed-role latency
  before raising concurrency.
- To reprocess a single event after fixing configuration, move the
  message from the DLQ back to the main queue (SQS "Move" or
  StartQueueRedrive). Already-tagged resources are no-ops on
  reprocessing.
- To roll back enforcement, set dry_run=true and redeploy; the Lambda
  then only logs. Tags already written are not removed by this system.

Verification performed
----------------------

See the delivery report for the exact commands run in this environment
(gofmt, go vet, go test -race, terraform fmt, terraform init
-backend=false and validate). Terraform validation requires downloading
the hashicorp/aws provider; Go tests require no network or AWS access.
