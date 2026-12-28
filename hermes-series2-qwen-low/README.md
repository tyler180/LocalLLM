# Tag Compliance Pipeline

An AWS multi-account tag compliance pipeline: CloudTrail API-call events are
routed through EventBridge to SQS, where a Go Lambda (AWS SDK v2) enforces a
tagging policy on newly created resources.

## What it does

When a resource-creating API call appears in CloudTrail, the pipeline:

1. Parses the EventBridge-wrapped CloudTrail event (`RunInstances`,
   `CreateVolume`, `CreateDBInstance`).
2. Resolves the source account and region from the event.
3. Derives `createdby` from the caller identity, including assumed roles
   (rendered as `assumed-role:<Role>/<Session>`).
4. Maps the source account to an `environment` value via a configurable
   account map (dev/qa/prod or anything you configure).
5. Enforces three required tags: `environment`, `managedby`, `createdby`.
6. Writes only missing tags; never overwrites existing values. Conflicting
   existing values are preserved and reported as conflicts in structured logs.
7. Skips Auto Scaling-managed launches (detected via the
   `aws:autoscaling:groupName` tag in `tagSpecifications`).
8. Runs in dry-run mode by default: it evaluates and logs what it would do
   without writing anything.

Supported events:

| API call | Service | Resources handled |
|---|---|---|
| `RunInstances` | EC2 | one or many instances per event |
| `CreateVolume` | EC2 | the created EBS volume |
| `CreateDBInstance` | RDS | the created DB instance |

## Architecture

```
CloudTrail (org/all accounts)
        |
        v
EventBridge default bus  --(rule: source in [aws.ec2, aws.rds],
        |                 detail-type = "AWS API Call via CloudTrail",
        |                 eventName in [RunInstances, CreateVolume,
        v                              CreateDBInstance])
     SQS main queue  <---- redrive policy (maxReceiveCount) ----+
        |                                                       |
        v                                                       v
Lambda ESM (ReportBatchItemFailures,            SQS dead-letter queue
 max concurrency 5, batch <= 10)                        |
        |                                        operator review +
        +--> EC2 DescribeTags/CreateTags             redrive
        +--> RDS ListTags/AddTags
        +--> STS AssumeRole (allowlisted
             cross-account roles only)
```

Components (Terraform module `terraform/modules/tag-compliance`):

- **EventBridge rule** filters CloudTrail events down to the three
  resource-creating calls before anything reaches the queue, so the Lambda
  only sees work it can act on.
- **SQS main queue** with long polling, a redrive policy to a **DLQ**
  (14-day retention), and a queue policy that only lets EventBridge (from
  this account, this rule) send messages.
- **Lambda** on `provided.al2023` (Go binary packaged as `bootstrap`),
  wired via an event source mapping with `ReportBatchItemFailures` and
  `bisect_batch_on_function_error` so only failed messages are retried.
- **IAM**: least-privilege execution role (queue consume only, logs,
  EC2/RDS tag read+write conditioned on the `managedby` tag value, and
  `sts:AssumeRole` restricted to the allowlisted role ARNs).
- **Alarms**: DLQ non-empty, queue age, Lambda errors, Lambda throttles.

## Repository layout

```
cmd/tag-compliance/        Lambda entrypoint (config -> resolver -> handler)
internal/config/           Env-var configuration loading and validation
internal/events/           EventBridge/CloudTrail parsing and classification
internal/policy/           Required-tag policy and merge/conflict logic
internal/awsclient/        TagWriter interface, SDK v2 impl, fakes, error taxonomy
internal/pipeline/         Batch orchestration: dedupe, concurrency, cancellation
internal/handler/          SQS -> Lambda adapter with partial batch failures
internal/pipelineerr/      Retryable / permanent / missing-resource taxonomy
terraform/modules/          Reusable module
terraform/examples/basic/  Concrete example configuration
testdata/                  Realistic CloudTrail event fixtures
```

## Configuration

All configuration is via environment variables (set by the Terraform module):

| Variable | Default | Meaning |
|---|---|---|
| `ACCOUNT_ENV_MAP` | (required) | JSON map of account ID -> environment, e.g. `{"111111111111":"dev"}` |
| `ROLE_ALLOWLIST` | `{}` | JSON map of account ID -> assumable role ARN for cross-account tagging |
| `MANAGED_BY` | `tag-compliance-pipeline` | Value enforced for the `managedby` tag |
| `DRY_RUN` | `true` | When true, evaluate and log only; never write tags |
| `MAX_CONCURRENCY` | `5` | In-batch message concurrency; hard-capped at 5 |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` (structured JSON logs) |
| `DEDUPE_TTL_SECONDS` | `600` | How long processed event IDs suppress duplicates |
| `HOME_ACCOUNT` | (auto) | Skip `sts:GetCallerIdentity` by pinning the home account |

## Tag semantics

- **Required tags**: `environment`, `managedby`, `createdby`. A message for
  an account with no mapped environment fails as a retryable error (it goes
  through redrive and eventually the DLQ rather than being silently dropped).
- **Preservation**: existing tags are never modified or deleted. Tags that
  already match the desired value are left alone.
- **Conflicts**: if a required tag exists with a different value, the existing
  value wins, the conflict is logged at WARN with resource, key, existing and
  desired values, and processing continues. Operators resolve conflicts
  out-of-band; the pipeline will not fight other systems.
- **Request tags**: user-supplied tags from the creation call (e.g. `Name`)
  are carried through to the resource if not already present, unless a policy
  tag governs the same key.
- **ASG skip**: instances launched with `aws:autoscaling:groupName` in
  `tagSpecifications` are skipped entirely; Auto Scaling owns their tags.

## Retry semantics

The handler classifies every message outcome:

| Outcome | Batch item failure? | Notes |
|---|---|---|
| tagged / compliant / conflict / dry-run / skipped-asg / skipped-failed-api / duplicate / unsupported / malformed / missing-resource | no | acknowledged; not redelivered |
| retryable error (throttling, 5xx, cancellation, unmapped account, transient resolve failure) | yes | SQS redelivers after visibility timeout |

- After `max_receive_count` (default 5) failures, the message is redriven to
  the DLQ, where the `dlq-messages` alarm fires.
- Malformed and unsupported events are **dropped deliberately** (logged at
  ERROR/INFO) because retrying them can never succeed; they do not alarm.
- Missing resources (`InvalidVolume.NotFound`, `DBInstanceNotFoundFault`,
  etc.) are dropped: the resource is gone, tagging is moot.
- A failed write **releases the dedupe claim**, so redelivery reprocesses the
  event instead of being suppressed as a duplicate.
- Dedupe is an in-process TTL cache keyed on the CloudTrail `requestID`
  (falling back to the EventBridge event id). It suppresses at-least-once
  redelivery duplicates within the window; it is not a distributed lock.
  Concurrent duplicate deliveries are handled by an atomic claim: exactly one
  processor wins, the rest report `duplicate`.
- Cancellation: when the Lambda context is cancelled (deploy, timeout),
  in-flight messages finish, unstarted ones are marked retryable and
  redelivered.

## Build and packaging

```sh
make build          # compiles cmd/tag-compliance for linux/<arch> and zips
                    # build/bootstrap.zip with the binary named `bootstrap`
make test-race      # go test -race ./...
make vet fmt-check  # go vet ./... and gofmt check
```

The zip is a flat `bootstrap` binary for the `provided.al2023` runtime.
Set `LAMBDA_ARCH=arm64|x86_64` to cross-compile.

## Deployment

Deployment requires real AWS credentials and is intentionally **not**
performed by this repository's tooling. From a credentialed environment:

```sh
make build
cd terraform/examples/basic
terraform init
terraform plan    # review; dry_run defaults to true
terraform apply
```

After the first apply, review dry-run logs (`/aws/lambda/<name>`), then flip
`dry_run = false` and re-apply to start enforcing.

### Cross-account role trust policy

In each target account, create the tagger role trusted by the Lambda role
(ARN is a module output):

```json
{
  "Version": "2012-10-17",
  "Statement": [{
    "Effect": "Allow",
    "Principal": {"AWS": "arn:aws:iam::<home-account>:role/<name>-lambda-role"},
    "Action": "sts:AssumeRole"
  }]
}
```

Attach a tag-only policy to that role:

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {"Effect": "Allow", "Action": ["ec2:DescribeTags", "ec2:CreateTags"], "Resource": "*"},
    {"Effect": "Allow", "Action": ["rds:ListTagsForResource", "rds:AddTagsToResource"], "Resource": "*"}
  ]
}
```

And add the account to `account_env_map` plus the role to `role_allowlist`.

## Operational recovery

- **DLQ triage**: messages in `<prefix>-dlq` failed `max_receive_count`
  times. Inspect via the SQS console or `aws sqs receive-message`. Common
  causes: unmapped account (fix `ACCOUNT_ENV_MAP`, redeploy), permission
  gaps (fix IAM/role trust), persistent throttling (raise limits).
- **Redrive after fixing the cause**:
  `aws sqs start-message-move-task --source-arn <dlq-arn> --destination-arn <queue-arn> --max-number-of-messages-per-task 100`
  (or re-send individual messages). Redrive is manual on purpose.
- **Conflict audit**: grep Lambda logs for `"msg":"tag conflict preserved"`
  to find resources whose existing tags disagree with policy.
- **Dry-run review**: with `DRY_RUN=true`, logs contain
  `dry-run would add N tags to <resource>` lines; use them to validate the
  account map and caller derivation before enabling writes.

## Limitations

- Dedupe is per-Lambda-instance and TTL-bounded; it mitigates but does not
  eliminate at-least-once duplicates across instances. Tag writes are
  idempotent upserts, so duplicates are harmless after the first win.
- `createdby` reflects the API caller, not necessarily the eventual owner;
  organizations that require an owner tag should extend the policy map.
- Conflicting existing tags are reported, never resolved automatically.
- The pipeline tags resources after creation; it does not prevent creation of
  untagged resources (that is an SCP/Config concern).
- RDS tagging uses the DB instance identifier as the resource name; for
  cloned/snapshot-created instances outside these three events, no tagging
  occurs.
- No integration test against live AWS is included (by design); the fake
  TagWriter and fixtures cover the logic offline.

## Testing

```sh
go test -race ./...
```

Tests are fully offline: realistic CloudTrail fixtures in `testdata/`, fake
tag writers, and coverage of multi-instance RunInstances, ASG skip, conflict
preservation, duplicate suppression (including concurrent duplicate
delivery), mixed batches with partial failures, throttling retry semantics,
missing resources, malformed payloads, cancellation, and the concurrency cap.