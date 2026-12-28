# Tag Compliance Pipeline — CloudTrail → EventBridge → SQS → Go Lambda

A working, offline-verified reference implementation that tags newly
created resources with compliance tags:

| Tag         | Value                                                        |
|-------------|--------------------------------------------------------------|
| `environment` | Derived from the source account via operator config (`dev`/`qa`/`prod`) — never guessed |
| `managedby`   | `MANAGED_BY` configuration value                            |
| `createdby`   | Derived from the CloudTrail `userIdentity` (assumed-role STS ARN, IAM user ARN, root, or principal) |

Handled events (EventBridge `AWS API Call via CloudTrail`):

- `ec2.amazonaws.com` `RunInstances` — **all** instances in `instancesSet.items`
- `ec2.amazonaws.com` `CreateVolume` — EBS volumes
- `rds.amazonaws.com` `CreateDBInstance` — RDS DB instances (tagged by ARN via `AddTagsToResource`)

## Architecture

```
CloudTrail (API calls)
  -> EventBridge rule (3 patterns only; everything else filtered out)
  -> SQS queue (visibility = 6x Lambda timeout; redrive to DLQ)
  -> Lambda event source mapping (ReportBatchItemFailures)
  -> Go Lambda (AWS SDK v2, provided.al2023, arm64)
       - parses the CloudTrail event, resolves source account + region
       - maps account -> environment (config); unmapped accounts fail the record
       - same account: task role. Other accounts: AssumeRole, only for
         roles in the ROLE_ACCOUNT_MAPPINGS allowlist
       - reads existing tags, then applies only missing/invalid tags
       - dry-run by default: logs the plan, makes no tagging calls
```

Records are processed concurrently, bounded to **5** in flight, with
context cancellation respected while waiting for a slot. Each record is
isolated: one record's failure never fails its batch-mates.

## Tagging rules

- **Preserve existing valid tags.** A non-empty existing value (and, for
  `environment`, one of `dev`/`qa`/`prod`) is never overwritten. If it
  differs from the desired value it is logged as a **conflict** and
  preserved. Missing or invalid values are written.
- **Auto Scaling instances are skipped** when the existing tags contain
  a non-empty `aws:autoscaling:groupName`.
- **Dry-run by default** (`DRY_RUN=true`). Flip to `false` only after
  inspecting dry-run logs.
- **Duplicates:** SQS is at-least-once. The handler deduplicates
  `eventID|resource` within an invocation and tagging is idempotent
  (a second pass sees the tags already present), so redelivery is safe.
- **Missing resources** (deleted between event and handling) are
  acknowledged as terminal — retrying cannot resurrect them.
- **Malformed messages** are reported as batch-item failures so they
  retry and eventually land in the DLQ instead of being silently dropped.
  Well-formed but unsupported event types are acknowledged (deleted).
- **Unmapped account / non-allowlisted role** fails the record (visible
  in the DLQ) rather than tagging with a guessed environment.

## Retry semantics

| Situation | Behaviour |
|---|---|
| Throttling / `RequestLimitExceeded` / transient 5xx on Describe or tagging calls | Retried in-process, exponential backoff with jitter, up to 4 attempts (100ms base, 2s cap), respecting context cancellation |
| Any other API error | No in-process retry; the record is reported in `BatchItemFailures` so SQS redelivers it (up to `max_receive_count`, then DLQ) |
| Batch-item failure | Only the failed `MessageId`s are retried; successful records in the batch are deleted |
| DLQ | Inspect, fix the cause, then replay (see Operational recovery) |

## Layout

```
cmd/lambda/main.go                  Lambda entrypoint (config -> clients -> handler)
internal/config/                    Env config: dry-run default, mappings, validation
internal/eventparse/                CloudTrail/EventBridge parsing, caller derivation
internal/tagging/                   Pure tag plan: apply / preserve / conflict / ASG skip
internal/handler/                   Concurrency-bounded batch handler, partial failures
internal/retry/                     Throttling-aware backoff with jitter
internal/awsclients/                AWS SDK v2 TaggingClient (EC2 CreateTags, RDS AddTagsToResource, STS AssumeRole)
fixtures/                           Realistic EventBridge/CloudTrail event JSON
terraform/modules/tag-compliance/   Reusable module: rule, queues, Lambda, IAM, alarms
terraform/examples/central-account/ Concrete example (copy terraform.tfvars.example)
scripts/build.sh                    Builds lambda.zip (GOOS=linux, arm64)
```

## Build and deploy

```sh
# 1. Build the Lambda package (local only, no AWS access)
make build            # or: sh scripts/build.sh  -> ./lambda.zip

# 2. Configure the example (replace placeholder account IDs)
cd terraform/examples/central-account
cp terraform.tfvars.example terraform.tfvars   # edit!

# 3. Deploy (dry-run is on by default)
terraform init
terraform plan
terraform apply

# 4. Verify dry-run logs show "would apply" entries, then go live:
#    set dry_run = false in terraform.tfvars and re-apply.
```

Source accounts need a role (e.g. `TagCompliance`) trusting the central
account, granting `ec2:CreateTags`, `ec2:DescribeInstances`,
`ec2:DescribeVolumes`, `rds:AddTagsToResource`, `rds:DescribeDBInstances`
in that account. The example's `role_account_mappings` must list exactly
those roles — the Lambda will refuse any account not on the allowlist.

## IAM / security notes

- Execution role: logs, `sqs:ReceiveMessage/DeleteMessage/GetQueueAttributes`
  on **this queue only**, the narrow Describe/tagging actions above, and
  `sts:AssumeRole` only on the allowlisted role ARNs.
- EC2/RDS tagging APIs require `Resource: "*"` (no resource-level
  conditions exist for them); the blast radius is bounded by the
  allowlist and by the handler only ever calling those APIs.
- SQS queue policy allows `SendMessage` only from the EventBridge rule
  (`aws:SourceArn` condition). DLQ redrive: `max_receive_count` (default 3).
- Secrets/credentials: none are stored in this repo. The deployer uses
  the standard AWS SDK credential chain; the Lambda uses its task role
  and `AssumeRole` for source accounts.

## Operational recovery

1. **DLQ not empty alarm fires.** Inspect the DLQ messages first — read
   the Lambda logs for the same `message_id` / `event_id`. Common causes:
   unmapped account, missing allowlist role, `AccessDenied` in a source
   account, or a genuinely malformed event.
2. **Fix the cause** (add the account mapping / role allowlist entry,
   fix source-account permissions, or accept that a malformed event is
   poison — then purge only that message after recording it).
3. **Replay:** move messages from the DLQ back to the main queue
   (SQS `StartMessageMovementTask`, or copy each message body to the main
   queue) after the fix is applied. Do not replay before fixing, or the
   messages will simply redrive again.
4. **Dry-run rollback:** if tagging misbehaves in production, set
   `dry_run = true` and re-apply; the Lambda stops writing immediately.
   Already-written tags are not removed by this pipeline.
5. **Conflicts** are data, not errors: they appear in logs as
   `existing valid tag conflicts with desired value; preserving existing`.
   Resolve by deciding which value is authoritative and correcting the
   mapping — the pipeline will not silently overwrite operator intent.

## Limitations

- **One deployment per account/region.** An EventBridge rule only sees
  CloudTrail events delivered to the account/region it lives in. The
  example deploys into a central account; use a centralised CloudTrail
  delivery design or deploy the module per account/region.
- **Eventual consistency.** CloudTrail/EventBridge delivery lags the
  API call; a resource may not be readable at first attempt (handled by
  retry / SQS redelivery, and "missing" is treated as terminal only when
  Describe returns no resource).
- **ASG detection** is by the `aws:autoscaling:groupName` tag at read
  time. Instances launched by an ASG before that tag propagates could
  be tagged; the race is small and ASG-launched instances are usually
  tagged by the ASG itself.
- **No tag removal / no reconciliation.** This pipeline only tags at
  creation. Resources created before deployment, or tagged incorrectly
  by other tools, are not reconciled (conflicts are reported, not fixed).
- **Environment is account-derived only.** Workloads that legitimately
  span accounts/environments need separate mappings, not inference.
- **RDS tagging requires the DB instance ARN**, resolved via
  `DescribeDBInstances`; if the instance is still creating and not yet
  visible, the record fails and SQS retries it.
- Tests are **offline only**: the AWS SDK client is exercised by a fake
  in unit tests. No live AWS calls are made by `make check`.

## Local verification (offline)

```sh
gofmt -l cmd internal        # no output expected
go vet ./...
go test -race ./...
terraform fmt -recursive terraform
cd terraform/examples/central-account
terraform init -backend=false -input=false
terraform validate
make build                   # produces lambda.zip
```

No deployment is performed by any of these commands.
