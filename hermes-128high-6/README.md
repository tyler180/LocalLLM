# AWS Multi-Account Tag Compliance Pipeline

A working reference implementation of an event-driven governance pipeline that
enforces required tags (`managedby`, `createdby`, optionally `environment`) on
AWS resources created across member accounts.

CloudTrail management events flow through EventBridge into SQS; a Go Lambda
(AWS SDK v2) consumes them with partial batch failure reporting, resolves the
creating principal and target account/region, assumes an allowlisted
cross-account role, and applies the governance tags — preserving any existing
valid tags and reporting conflicts instead of overwriting them.

Everything in this repository is built and tested **locally and offline**:
no AWS credentials are read, no live AWS APIs are contacted, and nothing is
deployed. Unit tests use in-memory fakes for EC2/RDS/STS.

## Architecture

```
Member accounts                     Governance account
┌───────────────────────┐           ┌──────────────────────────────────────────┐
│ EC2 / RDS / CloudTrail │           │                                            │
│  RunInstances          │  mgmt     │  EventBridge rule                         │
│  CreateVolume          ├──events──►│  (filter: aws.ec2 RunInstances|           │
│  CreateDBInstance      │           │   CreateVolume, aws.rds CreateDBInstance) │
└───────────────────────┘           │        │                                   │
                                     │        ▼                                   │
                                     │  SQS work queue ──► DLQ (maxReceiveCount) │
                                     │        │                                   │
                                     │        ▼ Event source mapping             │
                                     │  (ReportBatchItemFailures)                │
                                     │  Go Lambda (SDK v2, provided.al2023)      │
                                     │   ├─ parse EventBridge/CloudTrail envelope│
                                     │   ├─ derive createdby from caller identity│
                                     │   ├─ resolve environment from acct map    │
                                     │   ├─ dedupe by CloudTrail eventID (TTL)   │
                                     │   └─ assume TagComplianceRole ────────────┼──► member accounts
                                     │      (allowlisted ARN patterns)           │    (describe + tag)
                                     └───────────────────────────────────────────┘
```

Components (Terraform modules under `terraform/modules/`):

- **tag-compliance-pipeline** — governance-account stack: EventBridge rule with
  event filtering, SQS work queue + DLQ with redrive policy and queue policy
  (only this account's EventBridge rule may send), Lambda function with
  least-privilege IAM, event source mapping configured for
  `ReportBatchItemFailures`, and CloudWatch alarms (DLQ depth, Lambda errors,
  Lambda throttles).
- **tag-compliance-member-role** — deployed once per member account: the
  `TagComplianceRole` the pipeline assumes. Trust is pinned to the governance
  account (optionally with an external id); permissions are describe +
  create-tags for instances/volumes and describe/add-tags for RDS only.

A concrete wiring lives in `terraform/examples/basic/`.

## Event handling and tag enforcement

Handled creation events:

| Event | Service | Resources |
|---|---|---|
| `RunInstances` | aws.ec2 | one or more EC2 instances (multi-instance calls yield one tag operation per instance) |
| `CreateVolume` | aws.ec2 | one EBS volume |
| `CreateDBInstance` | aws.rds | one RDS instance (tagged via its ARN) |

Enforcement rules:

- **Required tags**: `managedby` (configured constant value) and `createdby`
  (derived from the CloudTrail caller identity). `environment` can be added to
  `TAG_REQUIRED_TAGS`; its value comes from the `TAG_ENVIRONMENT_ACCOUNT_MAP`
  JSON mapping of account id to dev/qa/prod. Accounts missing from the map
  skip environment enforcement and log `environment_not_mapped` (a warning,
  not a failure).
- **`createdby` derivation** (precedence order): assumed-role session issuer →
  `role/<RoleName>`; `:assumed-role/<Role>/<Session>` principal ARN →
  `role/<Role>`; IAM user → `user/<UserName>`; root → `root`; service-linked
  invocation → `service/<principal>`; otherwise `principal/<ARN>` or `unknown`.
- **Existing tags are preserved.** A tag that already matches the expected
  value is left alone; a tag with a different non-empty value is reported as a
  `conflict` violation and **never overwritten**. Missing or empty-valued
  required tags are added.
- **ASG-managed instances are skipped** (detected by the
  `aws:autoscaling:groupName` tag) — the autoscaler owns those tags.
- **Dry-run is the default** (`TAG_DRY_RUN=true`): the pipeline logs the exact
  plan (`dry_run_plan`) without calling any tagging API.

## Retry, dedupe, and failure semantics

The Lambda uses the SQS **partial batch response** (`ReportBatchItemFailures`),
so only failed messages are redelivered; successful and intentionally skipped
messages are ACKed and deleted.

- **ACKed (skipped, never redriven)**: irrelevant events, events whose API call
  failed (`errorCode` present), duplicate event IDs within the dedupe TTL
  (default 15 min), ASG-managed instances, resources that no longer exist
  (`resource_not_found` — avoids an infinite redrive loop against deleted
  resources), and accounts whose derived role is not allowlisted
  (`role_not_allowlisted`).
- **Failed (reported for redrive)**: malformed/unparseable message bodies,
  client setup failures (e.g. assume-role denied), and API errors including
  throttling. Throttled/failed messages have their dedupe entry released so
  redelivery can reprocess them.
- **DLQ**: after `maxReceiveCount` (default 5) receives, a message moves to the
  DLQ (14-day retention) and the `dlq-not-empty` alarm fires.
- **Cancellation**: on Lambda shutdown (context cancellation), every record not
  yet completed is reported as a batch item failure so SQS redelivers the whole
  remainder rather than silently dropping it.
- **Concurrency**: at most `TAG_MAX_CONCURRENCY` (hard-capped at 5, validated
  at config load and in Terraform variable validation) messages processed
  concurrently per invocation.

### Log events (structured JSON to stdout)

`batch_received`, `batch_complete`, `malformed_message`,
`skip_irrelevant_event`, `skip_failed_api_call`, `skip_duplicate`,
`skip_no_resources`, `skip_role_not_allowlisted`, `skip_asg_managed_instance`,
`expected_tags_error`, `cancelled_during_client_setup`, `client_setup_failed`,
`cancelled_mid_processing`, `resource_enforcement_failed`, `resource_not_found`,
`environment_not_mapped`, `tag_conflict`, `already_compliant`, `dry_run_plan`,
`dry_run_complete`, `enforcement_complete`, `tags_applied`,
`invalid_configuration`.

## Configuration (environment variables)

| Variable | Default | Purpose |
|---|---|---|
| `TAG_DRY_RUN` | `true` | Plan-only mode |
| `TAG_REQUIRED_TAGS` | `managedby,createdby` | Comma-separated enforced tags |
| `TAG_MANAGEDBY_VALUE` | `platform-team` | Value for `managedby` |
| `TAG_ENVIRONMENT_ACCOUNT_MAP` | `{}` | JSON `{"<account>":"dev\|qa\|prod"}` |
| `TAG_CROSS_ACCOUNT_ROLE_NAME` | `TagComplianceRole` | Role assumed in member accounts |
| `TAG_ALLOWED_ROLE_ARNS` | `arn:aws:iam::*:role/TagComplianceRole` | Comma-separated wildcard allowlist; the Lambda refuses accounts whose derived role does not match |
| `TAG_EXTERNAL_ID` | *(empty)* | Optional `sts:ExternalId` for assume-role |
| `TAG_MAX_CONCURRENCY` | `5` | 1..5, validated |
| `TAG_DEDUPE_TTL_SECONDS` | `900` | Dedupe window per CloudTrail event ID |
| `TAG_LOG_LEVEL` | `info` | `debug`/`info`/`warn`/`error` |
| `TAG_ROLE_SESSION_NAME` | `tag-compliance` | Assume-role session name |

The assume-role session duration is fixed at 15 minutes (validated to 1s..1h
at load); it is not env-configurable.

The Lambda's own account is resolved via `sts:GetCallerIdentity` at cold start;
events from that account are tagged with ambient credentials (no assume-role).

## Build, test, and deploy

Prerequisites: Go 1.24+, Terraform 1.5+ (for deploys only).

```sh
# Package the Lambda (linux/arm64 zip at build/tag-compliance.zip)
./scripts/build.sh

# Local quality gates (no AWS access)
gofmt -l .
go vet ./...
go test -race ./...
terraform fmt -recursive
cd terraform/modules/tag-compliance-pipeline && terraform init -backend=false && terraform validate
```

Deployment order (requires real AWS credentials — not performed here):

1. In each **member account**: deploy `tag-compliance-member-role` with
   `governance_account_id` = the governance account. Record the role ARNs.
2. In the **governance account**: from `terraform/examples/basic/`, set
   `member_account_ids`, `environment_account_map`, and `governance_role_arn`,
   then `terraform init && terraform plan && terraform apply`.
3. Verify dry-run behavior in CloudWatch logs (`dry_run_plan` events), review
   the plans, then flip `dry_run = false` and apply.
4. Wire `alarm_sns_topic_arn` to your on-call channel.

## Limitations

- **Creation-time only.** The pipeline tags resources at creation via CloudTrail
  events; it is not a continuous scanner. Resources created before deployment,
  or during CloudTrail/EventBridge/SQS outages, are not covered.
- **Eventual consistency.** CloudTrail delivery is typically seconds but can
  lag minutes; tagging happens after creation. Resources tagged by other
  systems concurrently may race (last-writer-wins on conflicting keys is
  prevented only for keys the pipeline itself writes).
- **In-memory dedupe.** The dedupe store is per-Lambda-instance; a message
  redelivered to a different instance within the TTL could be processed twice.
  Tag application is idempotent, so this is benign, but tag counts in logs may
  exceed one per event under heavy scale-out.
- **Three event types.** RunInstances, CreateVolume, CreateDBInstance. Other
  creation APIs (LaunchTemplate-based ASGs, EKS, etc.) are out of scope; ASG
  instances are deliberately skipped.
- **Region scope.** The pipeline tags in the region the event occurred in; it
  does not replicate tags globally.
- **No overwrite of conflicts.** Conflicting existing values are reported as
  violations in logs, not remediated — remediation policy is an organizational
  decision this pipeline intentionally does not make.

## Operational recovery

- **DLQ messages**: inspect the message body (the original EventBridge event),
  fix the cause (permissions, throttling, malformed producer), then redrive:
  `aws sqs start-message-move-task --source-arn <dlq> --destination-arn <work-queue>`
  (console: "Redrive messages from dead-letter queue"). The 14-day retention
  gives a full investigation window.
- **Assume-role failures** (`resource_enforcement_failed` with AccessDenied):
  check the member role exists, the governance account is in its trust policy,
  and the role matches `TAG_ALLOWED_ROLE_ARNS`.
- **Sustained throttling**: the alarms fire on Lambda `Throttles`; messages stay
  on the queue (visibility timeout is 6x the Lambda timeout) and redrive
  automatically. Raise reserved concurrency or reduce batch size if persistent.
- **Bad configuration rollout**: config is validated at cold start; an invalid
  config exits the init phase, so Lambda reports invocations errors and the
  queue backs up rather than silently mis-tagging. Fix the Terraform variables
  and re-apply.
- **Flipping dry-run**: set `dry_run = false` in the example (or
  `TAG_DRY_RUN=false`), apply, and watch `tags_applied` log events. Rollback is
  the reverse apply; already-applied tags are preserved by design.

## Repository layout

```
cmd/tag-compliance/          Lambda entrypoint
internal/config/             env-var configuration + validation
internal/model/              domain types (Event, ResourceRef, Violation, ...)
internal/logx/               structured JSON logging
internal/pipeline/           parser, tag planner, dedupe, processor, AWS clients
internal/pipeline/testdata/  realistic CloudTrail/EventBridge fixtures
terraform/modules/            reusable stacks (pipeline, member role)
terraform/examples/basic/    concrete deployment example
scripts/build.sh             Lambda packaging (linux/arm64)
```