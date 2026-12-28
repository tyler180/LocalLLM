# AWS Multi-Account Tag Compliance Pipeline

A working reference implementation of an infrastructure engineering pattern:
CloudTrail API events flow through EventBridge into SQS, and a Go Lambda
(AWS SDK for Go v2) enforces tagging compliance on every resource created by
`RunInstances` (including multi-instance calls), `CreateVolume`, and
`CreateDBInstance` — across multiple AWS accounts.

Everything in this repository is built and tested **locally and offline**.
No AWS credentials are read, no live AWS API is contacted, and nothing is
deployed by the tooling in this repo.

```
CloudTrail (management events)
        |
        v
EventBridge event bus  --(rule: aws.ec2/aws.rds,
        |                RunInstances/CreateVolume/CreateDBInstance)-->
        v
SQS main queue  <--redrive policy-->  SQS DLQ
        |
        v  (event source mapping, ReportBatchItemFailures,
        |   maximum_concurrency = 5)
Lambda (Go, provided.al2023, AWS SDK v2)
        |
        +-- own account:        EC2 DescribeTags/CreateTags, RDS List/AddTags
        +-- other accounts:     STS AssumeRole (allowlist only) -> same APIs
```

## What the pipeline enforces

For every created resource the pipeline guarantees two tags:

| Tag        | Value                                                          |
|------------|----------------------------------------------------------------|
| `managedby`| Configured value (default `tag-compliance`), applied if absent |
| `createdby`| Derived from the CloudTrail caller identity                    |

Rules:

- **createdby derivation handles assumed roles.** For `AssumedRole` calls the
  value is taken from `sessionContext.sessionIssuer` (the real IAM principal
  that assumed the role), falling back to the role session ARN, principal ID,
  or the caller ARN in that order. If no caller can be resolved, the message
  fails to the DLQ rather than tagging with an empty value.
- **Environment enforcement.** Source accounts map to `dev`/`qa`/`prod` via a
  configurable account mapping. Events from unmapped accounts are skipped
  with a warning; the pipeline never tags accounts it cannot classify.
- **Cross-account allowlist.** Events from accounts other than the pipeline's
  own are handled only if the account has an entry in the role allowlist; the
  Lambda then assumes that account's role via STS. Accounts absent from the
  allowlist are never contacted (the message fails so it surfaces via DLQ and
  alarms rather than silently).
- **Existing tags are preserved.** Tags already on a resource are never
  modified or removed. A tag that exists with a *different* value than the
  enforced one is reported as a **conflict** (error log + batch counter) and
  left in place.
- **Auto Scaling managed instances are skipped** when the resource carries
  the `aws:autoscaling:groupName` tag: their lifecycle belongs to the ASG.
- **Dry-run by default.** `TAG_COMPLIANCE_DRY_RUN` defaults to `true`; the
  pipeline then evaluates, logs planned changes, and calls no mutating API.
  Terraform's `dry_run` variable defaults to `true` as well.

## Supported events and resource kinds

| CloudTrail event    | Source        | Resources created                     | Tagging API            |
|---------------------|---------------|---------------------------------------|------------------------|
| `RunInstances`      | `aws.ec2`     | 0..N EC2 instances                    | `ec2:CreateTags`       |
| `CreateVolume`      | `aws.ec2`     | 1 EBS volume                          | `ec2:CreateTags`       |
| `CreateDBInstance`  | `aws.rds`     | 1 RDS instance (tagged by ARN)        | `rds:AddTagsToResource`|

Existing tags are read with `ec2:DescribeTags` / `rds:ListTagsForResource`.

## Failure handling and retry semantics

Three retry layers, innermost first:

1. **In-function throttling retries.** Every EC2/RDS call runs under an
   exponential-backoff-with-full-jitter retry loop (`internal/awsx.Retry`,
   default 4 attempts, 250 ms base). Only throttling error codes
   (`Throttling`, `RequestLimitExceeded`, `SlowDown`, ...) are retried;
   not-found codes (`InvalidVolume.NotFound`, `DBInstanceNotFoundFault`, ...)
   are permanent and the resource is skipped. Every wait honors context
   cancellation.
2. **Partial batch failures.** The Lambda uses SQS `ReportBatchItemFailures`:
   only messages that actually failed are returned as
   `batchItemFailures`, so successful messages are never redelivered.
3. **SQS redrive.** Failed messages are redelivered by SQS up to
   `maxReceiveCount` (default 5), then moved to the DLQ (14-day retention).
   Malformed/unparseable messages are poison: they burn their redrive budget
   and land on the DLQ for manual triage. Missing resources are *not*
   failures — they are skipped and logged.

Additional semantics:

- **Duplicates.** SQS is at-least-once. Within one invocation, identical
  resources are deduplicated across concurrent workers; across invocations,
  redelivery is idempotent because already-compliant resources produce no
  tag writes. Both paths are covered by tests
  (`TestConcurrentDuplicateDeliveryTagsOnce`,
  `TestAlreadyCompliantRedeliveryIsNoOp`).
- **Concurrency** is bounded at five in-flight messages per invocation
  (hard cap enforced in code inside the Lambda; the AWS provider's event
  source mapping gains a `maximum_concurrency` bound in provider v6, noted
  in the module).
- **Cancellation.** On Lambda timeout/shutdown, messages that had not started
  are reported as item failures (so SQS redelivers them) and no new API calls
  are made.
- **Mixed batches.** A batch with one malformed message and two good ones
  fails only the malformed one (tested).

## Configuration

All configuration is environment variables set by Terraform:

| Variable                             | Default                  | Meaning                                          |
|--------------------------------------|--------------------------|--------------------------------------------------|
| `TAG_COMPLIANCE_SELF_ACCOUNT_ID`     | (empty)                  | Account the Lambda runs in                      |
| `TAG_COMPLIANCE_ENVIRONMENTS`        | (empty)                  | `acct=dev;acct2=qa;...` account->environment map|
| `TAG_COMPLIANCE_ALLOWED_ROLES`       | (empty)                  | `acct=arn:aws:iam::acct:role/...` cross-account allowlist |
| `TAG_COMPLIANCE_DRY_RUN`             | `true`                   | Plan-only mode                                  |
| `TAG_COMPLIANCE_MANAGED_BY`          | `tag-compliance`         | Enforced `managedby` value                      |
| `TAG_COMPLIANCE_MAX_CONCURRENCY`     | `5` (hard cap 5)         | In-flight messages per invocation               |
| `TAG_COMPLIANCE_MAX_TAG_ATTEMPTS`    | `4`                      | Attempt budget per throttled API call           |
| `TAG_COMPLIANCE_ROLE_SESSION_NAME`   | `tag-compliance-pipeline`| STS session name                                |

## Repository layout

```
main.go                          Lambda entrypoint (SQS event -> processor -> partial failures)
internal/events/                 EventBridge/CloudTrail envelope parsing, resource extraction
internal/caller/                 createdby derivation (assumed-role aware)
internal/policy/                 tag rules: add-missing, preserve, conflicts, ASG skip
internal/awsx/                   AWS adapters: EC2/RDS taggers, STS assume-role, error
                                 vocabulary, throttling retry helper
internal/processor/              batch orchestration: concurrency, dedup, partial failures
internal/config/                 environment configuration
internal/logging/                JSON structured logger
testdata/                        realistic EventBridge/CloudTrail fixtures
terraform/modules/tag-pipeline/  reusable module: queues, DLQ, rule, IAM, Lambda, ESM, alarms
terraform/examples/complete/     concrete example deployment + cross-account role policy
```

## Build, test, and package (all offline)

```sh
make race        # go test -race ./...
make vet         # go vet ./...
make fmt-check   # gofmt -l .
make tf-fmt      # terraform fmt -recursive terraform
make tf-validate # terraform init -backend=false && terraform validate
make package     # GOOS=linux GOARCH=arm64 build -> dist/lambda.zip
```

`make package` produces a zip containing a single `bootstrap` binary
(provided.al2023 custom runtime, no AL2 compatibility needed).

## Deployment (requires your own AWS access; not performed by this repo)

1. `make package` to build `dist/lambda.zip`.
2. In each *target* account, create the cross-account role:
   - attach `terraform/examples/complete/cross-account-role-policy.json`;
   - trust policy allows `sts:AssumeRole` from the pipeline's Lambda execution
     role ARN (see the example's `lambda_role_arn` output);
   - restrict the trust to the pipeline account and, ideally, require
     `aws:SourceArn`/`aws:SourceAccount` conditions.
3. Edit `terraform/examples/complete/main.tf`: account IDs, role ARNs,
   `dry_run`, SNS topic for alarms.
4. `terraform init && terraform plan && terraform apply` from the example
   directory.
5. Verify dry-run behavior in CloudWatch Logs (search `dry-run: planned tag
   changes`), then flip `dry_run = false` when satisfied.

The stack assumes CloudTrail management events are already being delivered to
the chosen EventBridge bus (the default bus receives all management events
with no configuration).

## Operational recovery

- **DLQ triage:** messages on the DLQ are the full JSON EventBridge envelopes.
  Inspect one with the SQS console or:
  `aws sqs receive-message --queue-url <dlq_url> --max-number-of-messages 5`
- **Redrive after fixing the cause** (e.g. adding a missing allowlisted role
  or fixing a config typo):
  `aws sqs start-message-move-task --source-arn <dlq_arn> --destination-arn <queue_arn>`
  or use the console's "Monitor activities -> Redrive messages" (also supports
  a max-age filter).
- **Poison messages:** malformed envelopes fail identically on every
  delivery; they will always land on the DLQ. Delete them after review —
  redriving will not help.
- **Conflict reports:** search logs for `tag conflict, preserving existing
  value`. These resources keep their existing tag values by design; reconcile
  ownership or change the enforced value deliberately.
- **Backlog:** the `queue-age` alarm fires when the oldest message exceeds 15
  minutes. Cause is usually Lambda throttling or a downstream API outage; the
  queue buffers up to its retention while you scale.
- **Rollback:** the Lambda is stateless; redeploys are atomic per version.
  Setting `dry_run = true` is an instant behavioral rollback of enforcement.

## Alarms

Created by the module (optionally wired to SNS via `alarm_sns_topic_arn`):

- DLQ `ApproximateAgeOfOldestMessage > 0` (anything landed on the DLQ)
- Lambda `Errors > 0`, Lambda `Throttles > 0`
- Main queue age > 900 s (pipeline falling behind)

## Limitations

- **Create-time coverage only.** The pipeline tags resources when the creating
  API call is observed. Resources created before deployment, by paths not
  covered (e.g. CloudFormation, service-linked creations), or in accounts
  without CloudTrail->EventBridge delivery are not tagged. A periodic
  remediation scan is a separate tool.
- **At-least-once, eventually consistent.** Tag enforcement trails resource
  creation by seconds (CloudTrail delivery latency). Consumers that require
  tags at creation time should use tag-based IAM conditions carefully.
- **Conflicts are reported, not resolved.** An existing different value wins;
  humans reconcile. This is deliberate (never overwrite someone's tag) but
  means compliance is not guaranteed for pre-tagged resources.
- **No resource-level IAM scoping for tagging APIs.** EC2/RDS tagging APIs do
  not support resource-level permissions, so the Lambda policy grants
  `ec2:CreateTags`/`rds:AddTagsToResource` on `*`. Least privilege is instead
  enforced by the cross-account allowlist and dry-run default.
- **RDS ARN assumption.** `CreateDBInstance` events are tagged by ARN; if the
  event only carries an identifier, the ARN is constructed from
  region/account/identifier.
- **Single-region per event.** Each event is processed in its own region;
  there is no global rate limiting across regions beyond the per-invocation
  concurrency cap.
- **No CloudWatch EMF metrics.** Observability is structured JSON logs plus
  built-in Lambda/SQS metrics and alarms; adding EMF counters is straightforward
  if dashboards are needed.