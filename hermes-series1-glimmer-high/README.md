# AWS Multi-Account Tag Compliance Pipeline

CloudTrail API events for EC2 `RunInstances`, EC2 `CreateVolume`, and RDS
`CreateDBInstance` are filtered by EventBridge, delivered to SQS, and
processed by a Go Lambda (AWS SDK v2) that enforces three required tags:

- `environment` — derived from a configurable account-to-environment map
  (`dev` / `qa` / `prod`). Unmapped accounts are skipped, never tagged.
- `managedby` — a single configured value (default `tag-compliance`).
- `createdby` — derived from the CloudTrail caller identity. Assumed roles
  resolve to the session name (the identity that assumed the role); IAM
  users resolve to their user name; other callers fall back to ARN,
  principal ID, or account ID.

Existing valid tags are preserved. If a required tag already exists with a
different value, the existing value is kept, a `conflicts` entry is logged,
and the other missing tags are still applied. Auto Scaling managed EC2
instances (detected via the `aws:autoscaling:groupName` tag) are skipped.
Dry-run is on by default: the Lambda logs what it would apply and makes no
tag writes.

## Architecture

    CloudTrail (API events)
         |
         v  (EventBridge, detail-type "AWS API Call via CloudTrail")
    EventBridge rule  (source aws.ec2 / aws.rds,
                       eventName RunInstances / CreateVolume / CreateDBInstance)
         |
         v
    SQS queue  --maxReceiveCount-->  DLQ
         |
         v  (Lambda event source mapping, ReportBatchItemFailures)
    Go Lambda  --local account: own credentials
                 --cross-account: STS AssumeRole (allowlisted only)
         |
         +--> EC2 DescribeInstances / DescribeVolumes / CreateTags
         +--> RDS DescribeDBInstances / AddTagsToResource

Key properties:

- Source account and region come from the event envelope / detail, not from
  the Lambda's own account. Cross-account tagging only happens when the
  source account is on the `ALLOWED_ACCOUNTS` allowlist, using the
  allowlisted role (`CROSS_ACCOUNT_ROLE_ARN_TEMPLATE`, default
  `arn:aws:iam:{account}:role/{role}`).
- Batch processing is bounded to five in-flight messages (`MAX_CONCURRENCY`,
  also enforced by the event source mapping's `maximum_concurrency`). The
  Lambda returns `BatchItemFailures` for only the failed messages, so
  successful messages are deleted and failures are retried by SQS until
  `maxReceiveCount`, then moved to the DLQ.
- Duplicate deliveries (same event ID + resource) within a Lambda process
  lifetime are de-duplicated in memory and treated as success.
- Structured JSON logs (slog) record message/event/account/region,
  applied tags, would-apply tags in dry-run, conflicts, skips, and failures.

## Repository layout

    cmd/lambda/main.go          Lambda entrypoint + cross-account factory
    internal/config/            Environment configuration, validation
    internal/event/             CloudTrail/EventBridge event parsing
    internal/tags/              Desired-tag computation and merge planning
    internal/client/            ResourceClient interface + AWS SDK v2 impl
    internal/processor/         SQS batch processing, partial failures
    fixtures/                   Realistic EventBridge/CloudTrail events
    terraform/modules/tag-compliance/  Reusable module
    terraform/examples/complete/       Concrete example + target-account role
    scripts/package.sh          Build + zip the Lambda
    Makefile                    build / package / test / check / terraform targets

## Build and test (local only)

    make package          # build/bootstrap (linux/arm64) + build/tag-compliance.zip
    gofmt -l ./cmd ./internal   # must print nothing
    go vet ./...
    go test -race ./...

No AWS credentials are read and no AWS API is contacted by the tests. The
processor is tested against fake EC2/RDS clients using the fixtures,
including concurrent duplicate delivery, mixed successful/failed batches,
ASG skipping, conflicts, missing resources, throttling, dry-run, and
cancellation.

## Deploy (example)

    # 1. Build the Lambda zip
    make package

    # 2. Configure the example
    cp terraform/examples/complete/terraform.tfvars.example \
       terraform/examples/complete/terraform.tfvars
    # Edit account_env_mappings to your real accounts.

    # 3. Create the cross-account role in each TARGET account (the example
    #    creates it in the deploying account as a single-account demo).
    #    The role must trust the central account and allow only:
    #    ec2:DescribeInstances, ec2:DescribeVolumes, ec2:CreateTags,
    #    rds:DescribeDBInstances, rds:AddTagsToResource.

    # 4. Apply, with dry_run = true first
    cd terraform/examples/complete
    terraform init
    terraform plan
    terraform apply

    # 5. Verify in CloudWatch logs that "dry-run: would apply tags" entries
    #    look correct, then set dry_run = false and apply again.

`terraform fmt -recursive` and `terraform init -backend=false && terraform
validate` are run from the project root / example directory; `validate`
requires the AWS provider to be downloadable.

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `DRY_RUN` | `true` | Log intended tags only; make no writes |
| `MANAGED_BY` | `tag-compliance` | Required `managedby` value |
| `ACCOUNT_ENV_MAPPINGS` | required | JSON object account ID -> `dev`/`qa`/`prod` |
| `ALLOWED_ACCOUNTS` | all mapped accounts | JSON array of accounts that may be assumed |
| `LOCAL_ACCOUNT_ID` | required | Account that runs the Lambda |
| `CROSS_ACCOUNT_ROLE_NAME` | `TagComplianceRole` | Assumed role name in target accounts |
| `CROSS_ACCOUNT_ROLE_ARN_TEMPLATE` | `arn:aws:iam:{account}:role/{role}` | Role ARN template |
| `MAX_CONCURRENCY` | `5` | In-flight messages per batch (1-5) |

## Retry semantics

| Failure | Behaviour |
|---|---|
| Throttling / transient AWS errors | Message reported in `BatchItemFailures`; SQS redelivers after the visibility timeout until `maxReceiveCount`, then DLQ. |
| Missing resource (NotFound) | Reported as failure; retries, then DLQ. (The resource may be deleted before tagging.) |
| Malformed / unparseable event | Reported as failure; retries, then DLQ. Not auto-classified as permanent in code — operators should inspect the DLQ and fix the producer/filter if it recurs. |
| Unsupported event, error event (`errorCode`), unmapped account, ASG instance, duplicate | Success (no `BatchItemFailure`); message is deleted. |
| Tag conflict | Success; existing value preserved, conflict logged. |
| Context cancellation / Lambda timeout | Unfinished messages are reported failed (or the whole batch fails if cancelled before work starts) so SQS redelivers them. |

Partial batch failures mean one bad message never blocks good messages in
the same batch.

## Operational recovery

- **DLQ non-empty** (alarm `tag-compliance-dlq-depth`): inspect messages
  with `aws sqs receive-message` on the DLQ, check Lambda logs for the
  `message failed` entries, fix the cause (missing role, unmapped account,
  throttling, deleted resource), then redrive:
  `aws sqs start-message-move-task --source-arn <DLQ_ARN> --destination-arn <QUEUE_ARN> --message-move-type DLQ_ALL_MESSAGES`
  (or move messages back manually). Do not redrive until the cause is
  fixed, or the same messages will fail again.
- **Lambda errors alarm**: check the function logs; most causes are
  configuration (bad `ACCOUNT_ENV_MAPPINGS`, missing `LOCAL_ACCOUNT_ID`)
  or missing cross-account roles.
- **Queue age alarm**: indicates a backlog — check event source mapping
  enabled state, Lambda concurrency, and throttling in logs.
- **Rolling out enforcement**: stay in dry-run until `would_apply` logs
  are reviewed; flip `dry_run` to `false` only after that review.

## Limitations

- Deduplication is in-memory per Lambda process. SQS is at-least-once, so
  a redelivery after a process restart can re-run tagging; tagging is
  idempotent (existing correct tags are a no-op), but this is not a
  durable exactly-once guarantee.
- ASG detection uses the `aws:autoscaling:groupName` tag on the instance.
  An instance launched by an ASG before that tag propagates could be
  tagged; the tag is applied by the ASG at launch in practice.
- `createdby` for assumed roles uses the session name. Session names are
  caller-chosen and not globally unique; the source account is logged
  alongside it.
- CloudTrail-to-EventBridge delivery has latency (typically seconds to a
  minute), so tags may appear after resource creation. This pipeline does
  not backfill resources created before deployment.
- The Lambda assumes the cross-account role per account per batch (with
  in-process caching). High event volumes across many accounts will make
  more AssumeRole calls than a single shared credential would.
- EC2 `CreateTags` and RDS `AddTagsToResource` use `*` resource scope in
  the Lambda/cross-account policies because tag APIs do not support
  resource-level conditions for these actions; the describe-first flow
  limits writes to resources named by trusted CloudTrail events.
