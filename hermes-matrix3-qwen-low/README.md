# AWS Multi-Account Tag Compliance Pipeline

Reference implementation of an infrastructure-engineering benchmark:
CloudTrail API events flow through EventBridge into SQS, where a Go Lambda
(AWS SDK v2) enforces tagging policy on newly created EC2 instances, EBS
volumes, and RDS instances across multiple AWS accounts.

Everything here is local-only: the code, tests, and Terraform never contact
AWS. Tests use in-process fakes; Terraform is validated with
`terraform init -backend=false` + `terraform validate`.

## Architecture

```
CloudTrail (management events, all accounts)
        |
        v
EventBridge default bus  -- filter: aws.ec2/aws.rds +
        |                 RunInstances | CreateVolume | CreateDBInstance
        v
SQS main queue  <---- redrive policy (maxReceiveCount) ----+
        |                                                  |
        v                                                  v
Lambda event source mapping (ReportBatchItemFailures)   SQS DLQ
  - bounded concurrency (max 5 in-process + ESM cap)
  - per-message partial batch failures
        |
        v
Policy engine (internal/policy)
  - environment from account->env mapping (dev/qa/prod)
  - required tags: environment, managedby, createdby
  - createdby derived from caller identity incl. assumed roles
  - allowlisted cross-account role assumption (STS)
  - preserve existing tags, report conflicts, skip ASG-managed
```

### Components

- `internal/events` — parses EventBridge-wrapped CloudTrail JSON (raw or
  SNS-wrapped), extracts created resource IDs for the three event types,
  resolves account/region, and derives `createdby` from `userIdentity`
  (assumed-role ARNs collapse to `role:<RoleName>` so the value is stable
  across sessions; IAM users become `user:<name>`).
- `internal/policy` — pure rules: account->environment mapping, required
  tags, conflict detection (existing values are preserved and reported,
  never overwritten), `aws:`-prefixed tags are never touched.
- `internal/tagger` — orchestration: bounded concurrency (hard cap 5,
  enforced by a semaphore and validated at construction), context
  cancellation, throttle-aware bounded retries with exponential backoff,
  partial batch failure collection, structured JSON logging.
- `internal/awsapi` — AWS SDK v2 implementations (EC2 `DescribeTags` /
  `CreateTags`, RDS `ListTagsForResource` / `AddTagsToResource`, STS
  assume-role credential caching). Not unit tested against live AWS; the
  tagger is tested through fakes.
- `cmd/tagger` — Lambda entry point: config from environment, dedupe cache
  keyed by CloudTrail EventID (a failed message keeps its SQS MessageID on
  redrive, so keying dedupe on MessageID would swallow retries — EventID
  plus idempotent tagging is the correct pairing), partial-failure response
  mapping.

### Tag policy

Required tags on every managed resource:

| Tag         | Source                                              |
|-------------|-----------------------------------------------------|
| environment | account ID -> dev/qa/prod mapping (configuration)  |
| managedby   | configured constant (`MANAGED_BY`)                 |
| createdby   | derived from the CloudTrail caller identity        |

Rules:
- Existing tags are preserved. If an existing tag conflicts with policy,
  the conflict is logged/reported and the existing value is kept.
- Resources carrying managed-service tags (`aws:autoscaling:*`, EMR, EB)
  are skipped and reported as `asg_managed`.
- Accounts with no environment mapping are rejected (fail-safe).
- Dry-run is the default (`DRY_RUN=true`); EC2 uses the native `DryRun`
  flag, RDS plans are logged without mutation.

### Configuration (Lambda environment)

| Variable          | Meaning                                             |
|-------------------|-----------------------------------------------------|
| PIPELINE_ACCOUNT  | account the pipeline runs in                       |
| MANAGED_BY        | value for the managedby tag (required)             |
| ACCOUNT_ENV_MAP   | `acct=env,...` pairs, e.g. `111=prod,222=dev`      |
| ROLE_ALLOWLIST    | `acct=roleArn,...` cross-account roles permitted   |
| DRY_RUN           | `true` (default) or `false`                        |
| MAX_CONCURRENCY   | 1..5 (default 5)                                   |

## Retry semantics

1. In-handler: only throttle errors (`RequestLimitExceeded`,
   `Throttling*`, `SlowDown`, ...) are retried, up to 3 attempts with
   exponential backoff (200ms base, doubled), respecting context
   cancellation.
2. Partial batch failures: any message whose resource tagging ultimately
   fails is returned in `BatchItemFailures` (ESM
   `ReportBatchItemFailures`), so SQS redelivers only that message.
3. Redrive: after `maxReceiveCount` (default 4) deliveries a message moves
   to the DLQ (14-day retention).
4. Permanent errors: malformed messages and missing resources are
   classified permanent (`ErrMalformed`, `ErrMissingResource`). They are
   still reported as batch failures (so they land on the DLQ for review)
   but are never retried in-handler.
5. Dedupe: successful events are cached by CloudTrail EventID for 15
   minutes per execution environment; duplicates within a batch and
   concurrent duplicate deliveries collapse to one processing. Failed
   messages release their reservation and remain redeliverable.

## Build, test, package

```
make check     # go vet ./... + go test -race ./...
make build     # linux/arm64 binary -> build/bootstrap
make package   # build/tagger.zip (provided.al2023 handler: bootstrap)
```

Terraform (local validation only; no apply):

```
terraform fmt -recursive terraform/
cd terraform/examples/basic
terraform init -backend=false
terraform validate
```

`validate` requires `build/tagger.zip` to exist (run `make package` first)
because the module archives the Lambda artifact via `archive_file`.

## Deployment (real environment, not performed here)

1. `make package` to produce `build/tagger.zip`.
2. In each target account, create `tag-pipeline-target` role trusting the
   pipeline account with an `aws:SourceArn`/`aws:SourceAccount` condition,
   granting `ec2:DescribeTags`, `ec2:CreateTags`,
   `rds:ListTagsForResource`, `rds:AddTagsToResource` scoped to
   `allowed_regions`.
3. Point CloudTrail at the EventBridge bus used by the module (default bus
   works if CloudTrail delivers "AWS API Call via CloudTrail" events).
4. `terraform plan`/`apply` the example (or your own wiring) with real
   account IDs, environment mappings, and role allowlist.
5. Keep `dry_run = true` initially; review the structured logs
   (`dry-run: planned tags` entries), then flip to `false`.

## Limitations

- The Lambda dedupe cache is per execution environment; two Lambda
  instances processing the same event concurrently would both tag. This is
  harmless (tagging is idempotent) but produces duplicate API calls. A
  DynamoDB-backed dedupe table would close the gap.
- RDS has no dry-run for tag APIs; dry-run mode only logs the plan.
- Tag conflicts are reported, not auto-resolved; a human must reconcile.
- Only the three creation events are handled. Tag drift on existing
  resources needs a separate periodic scanner.
- EC2/RDS tag IAM actions cannot be resource-scoped; the module restricts
  by region condition instead.
- The example wiring assumes one pipeline account assuming into each
  target account; a delegated-admin or Organizations-based design would
  scale further.

## Operational recovery

- DLQ alarms fire on any visible message. Investigate via the structured
  logs (JSON, keyed by `event_id`, `message_id`, `resource_id`).
- To replay: drain the DLQ back to the main queue (e.g. `aws sqs
  start-message-move-task` in reverse, or a small script), after fixing
  the root cause (mapping, role, region).
- Malformed-message floods usually mean a new event type reached the rule;
  widen `internal/events` extractors rather than suppressing.
- Concurrency incidents: the ESM `maximum_concurrency` and in-process
  semaphore are both capped at 5 by design; raise both together only after
  checking account-level EC2/RDS API quotas.

## Project layout

```
cmd/tagger/            Lambda entry point + handler tests (dedupe, partial failures)
internal/events/       CloudTrail/EventBridge parsing + fixtures (testdata/)
internal/policy/       tag policy rules (pure, unit tested)
internal/tagger/       orchestration: concurrency, retries, partial failures
internal/awsapi/       AWS SDK v2 clients (live-AWS only, fake-tested upstream)
terraform/modules/     reusable module: queue, DLQ, rule, Lambda, IAM, ESM, alarms
terraform/examples/    concrete multi-account example
Makefile               build/package/check targets
```