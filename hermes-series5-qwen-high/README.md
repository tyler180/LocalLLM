# AWS Multi-Account Tag Compliance Pipeline

A production-shaped reference implementation: CloudTrail API-call events for
resource creations are routed through EventBridge to SQS, and a Go Lambda
(AWS SDK v2) enforces a tagging policy across member accounts by assuming
allowlisted cross-account roles.

Everything here runs and is verified **locally and offline** — unit tests use
injected fakes, `terraform validate` needs no credentials, and nothing in this
repository contacts live AWS APIs.

## What it does

For every creation event (`RunInstances` — including multi-instance calls,
`CreateVolume`, `CreateDBInstance`):

1. Resolve source account, region, and caller identity (IAM user, assumed
   role, or AWS account).
2. Map the account to an `environment` (`dev`/`qa`/`prod`) from configurable
   account mappings; accounts outside every mapping are skipped (logged, not
   failed).
3. Derive `createdby` from the caller identity, including the assumed-role
   form `arn:aws:sts::<acct>:assumed-role/<role>/<session>`.
4. Fetch current tags, then evaluate the policy:
   - **Idempotent**: resources already carrying all required tags are left
     untouched (no API call).
   - **Never overwrite**: a required tag present with a *different* value is
     reported as a conflict in structured logs and left as-is.
   - **ASG-managed instances skipped**: any `aws:autoscaling:*` tag (e.g.
     `aws:autoscaling:groupName`) means the Auto Scaling group owns the
     resource; the pipeline does not touch it.
   - Existing tags (Name, team, …) are always preserved.
5. Apply the missing required tags (`managedby`, `createdby`, `environment`
   by default) via `CreateTags` / `AddTagsToResource` — in the member account,
   through the allowlisted cross-account role, or directly for the pipeline
   account.
6. **Dry-run by default**: with `dry_run = true` (the default in code, config,
   and Terraform) the pipeline plans and logs every action but makes no
   tagging calls.

## Architecture

```
 member accounts                pipeline account
┌───────────────────┐      ┌────────────────────────────────────────────┐
│ CloudTrail        │      │                                            │
│  └─ EventBridge   │  A   │  EventBridge rule (event pattern:          │
│     default bus   │──┐   │    RunInstances/CreateVolume/CreateDBInst) │
└───────────────────┘  │   │        │                                   │
  (or: member rules ───┤   │        v                                   │
   putEvents to ───────┼──▶│  custom event bus ──▶ SQS queue (+ DLQ)    │
   central bus)        │   │                    │ ESM (batch=5,         │
                       │   │                    │ ReportBatchItemFailures)
                       │   │                    v                       │
                       │   │   Lambda (Go, SDK v2, concurrency cap 5)   │
                       │   │     ├─ parse + policy evaluate (pure)      │
                       │   │     ├─ worker pool (bounded, ctx-aware)    │
                       │   │     └─ STS AssumeRole ──▶ member accounts  │
                       │   │          (TagComplianceTargetRole)          │
                       │   └────────────────────────────────────────────┘
```

Two supported topologies for getting events onto the bus:

- **Single account**: a CloudTrail with EventBridge target in the pipeline
  account; use `event_bus_name = "default"`.
- **Multi-account (example default)**: a central custom bus
  (`tag-compliance-events`) in the pipeline account; each member account runs
  a small EventBridge rule that matches the creation events on its own default
  bus and does `events:PutEvents` onto the central bus (bus policy grants
  `PutEvents` to the configured member accounts). A member-side rule looks
  like:

  ```json
  {
    "source": ["aws.ec2", "aws.rds"],
    "detail-type": ["AWS API Call via CloudTrail"],
    "detail": {
      "eventName": ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  }
  ```

  with target `arn:aws:events:<pipeline-region>:<pipeline-account>:event-bus/tag-compliance-events`.

## Repository layout

```
cmd/tag-compliance-lambda/     Lambda entrypoint (config load, STS wiring, handler)
internal/config/               config load/validate from TAG_COMPLIANCE_CONFIG JSON
internal/events/               CloudTrail event parsing + fixtures + parser tests
internal/tags/                 pure policy evaluation (idempotency, conflicts, ASG)
internal/remediation/          Tagger interface, error classification, AWS impl,
                               cross-account client factory (role allowlist)
internal/pipeline/             SQS batch handler: dedupe, partial failures, retries
internal/logging/              structured JSON logging
terraform/modules/tag-compliance-pipeline/    queues, bus, rule, Lambda, IAM, alarms
terraform/modules/tag-compliance-target-role/ member-account role (trust = pipeline acct)
terraform/examples/default/    concrete multi-account example
```

## Configuration

The Lambda is configured entirely by the `TAG_COMPLIANCE_CONFIG` environment
variable (rendered by Terraform from module variables), so one binary deploys
to every environment:

```json
{
  "pipeline_account": "444444444444",
  "dry_run": true,
  "default_managedby": "tag-compliance-pipeline",
  "required_tags": ["managedby", "createdby", "environment"],
  "concurrency": 5,
  "environments": {
    "dev":  ["111111111111"],
    "qa":   ["222222222222"],
    "prod": ["333333333333"]
  },
  "cross_account_roles": {
    "222222222222": "arn:aws:iam::222222222222:role/TagComplianceTargetRole",
    "333333333333": "arn:aws:iam::333333333333:role/TagComplianceTargetRole"
  }
}
```

Validation rules: every account must map to exactly one environment; role
ARNs must belong to the account they are keyed by; roles may only be defined
for mapped accounts; concurrency is bounded to 1–50 (default 5); `dry_run`
defaults to **true**.

## Retry semantics

| Outcome | Example | Handling |
|---|---|---|
| Success | tags applied / already compliant / dry-run plan | message ACKed |
| Permanent, no retry | malformed JSON, unsupported event, unknown account, resource not found, access denied | logged at ERROR, message **ACKed** — redriving cannot fix it and would only burn DLQ attempts |
| Transient | throttling, 5xx, network, context cancellation | reported as a **batch item failure** (partial-batch reporting), message becomes visible again after the visibility timeout and is redriven |
| Conflict | required tag exists with a different value | logged at WARN with existing/desired values, message ACKed, tag never overwritten |

- Redrive policy: after `max_receive_count` (default 5) receives, the message
  moves to the DLQ (14-day retention) and the `dlq-messages` alarm fires.
- `ReportBatchItemFailures` (ESM `function_response_types`): one throttled
  resource fails only its own message; batch-mates are still deleted.
- Partial resources within one event: if any resource fails transiently the
  whole message redrives; redelivery is safe because tagging is idempotent.
- `visibility_timeout_seconds` (300) > Lambda timeout (120) so in-flight
  messages are never redriven mid-processing.
- Duplicate delivery (SQS is at-least-once): identical resource IDs within a
  batch are collapsed by a singleflight dedupe; across batches, the
  already-compliant check makes redelivery a no-op. Both are covered by tests
  (`TestConcurrentDuplicateDelivery*`, `TestSequentialRedeliveryIsIdempotent`).

## Concurrency and cancellation

- Lambda `reserved_concurrent_executions = 5` (module default) caps parallel
  executions; the event source mapping inherits the cap.
- Inside one invocation, a worker pool of `concurrency` (default 5, hard-capped
  at 50 by config validation) processes batch messages with a bounded queue.
- Every worker checks `ctx.Err()` before starting work; SDK calls and the
  STS assume-role call are context-aware, so a Lambda shutdown/timeout fails
  unprocessed messages (they redrive) instead of dropping them.
  `TestCancellationFailsUnprocessedMessages` covers this.

## Build, test, package (all offline)

```sh
make build     # CGO_ENABLED=0, GOOS=linux GOARCH=arm64 -> build/tag-compliance-lambda.zip
make test      # go test -race -count=1 ./...   (fixtures + fakes only, no AWS)
make vet       # go vet ./...
make fmt-check # gofmt + terraform fmt -check
make validate  # terraform init -backend=false + validate for both modules + example
make lint      # fmt-check + vet + test
```

## Deployment (requires real AWS accounts; not exercised here)

1. `make build` produces `build/tag-compliance-lambda.zip`.
2. Per member account: deploy `modules/tag-compliance-target-role` with
   `pipeline_account_ids = ["<pipeline account>"]` (optionally set
   `external_id`). The role trusts only the pipeline account.
3. Deploy the member-side EventBridge forwarding rule (snippet above) pointing
   at the central bus; grant the bus policy the member account.
4. In the pipeline account, instantiate `modules/tag-compliance-pipeline`
   (see `terraform/examples/default`) with the environment mappings and role
   allowlist. It deploys in dry-run.
5. Review dry-run logs (`action=dry_run` entries show planned tags and
   conflicts) for a full cycle.
6. Flip `dry_run = false` and redeploy.
7. Wire `alarm_sns_topic_arn` to a real topic/paging before production.

## Member account onboarding

1. Create the account mappings entry (exactly one environment per account).
2. Deploy the target role module in the account.
3. Add the role ARN to `cross_account_role_arns` and the account to
   `cross_account_event_sources`.
4. Deploy the forwarding rule. Accounts absent from the mappings are skipped
   by the pipeline (logged as `account not mapped to an environment`), so a
   new account can emit events before it is onboarded safely.

## Operational recovery

- **DLQ triage**: each DLQ message body is the original EventBridge event.
  Inspect, fix the cause (e.g. add the missing role/mapping), then redrive
  with the SQS console "Start time-shifting" or
  `aws sqs start-message-move-task`. Because processing is idempotent,
  redriving messages that already succeeded is safe.
- **Stuck backlog**: `queue-age` and `iterator-age` alarms catch a stalled
  pipeline. Usual causes: concurrency cap too low (raise
  `reserved_concurrency`), throttling storm (raise `batch_size`/backoff is
  automatic via redrive), or a bad config (check `TAG_COMPLIANCE_CONFIG`).
- **Bad config deploy**: config is validated at init; an invalid config fails
  the Lambda at startup, ESM polling stops, and messages age on the queue
  (alarm fires). Fix and redeploy; nothing is lost (14-day retention).
- **Tag conflicts**: query CloudWatch Logs for `msg="tag conflict"` to find
  resources whose existing tags disagree with policy; reconcile the resource
  or the policy manually. The pipeline will never overwrite them.
- **Rollback**: the module is versioned; `terraform plan` after reverting a
  variable change shows exactly what changes. The Lambda is stateless; the
  queue is the source of truth for pending work.

## Limitations

- **Eventual consistency**: resources are tagged seconds after creation
  (CloudTrail → EventBridge → SQS → Lambda). Short-lived resources may expire
  before tagging; `ErrNotFound` on a vanished resource is logged and acked.
- **RDS ARNs**: `CreateDBInstance` events do not always carry the DB
  identifier; the parser derives it from the response element and falls back
  to naming conventions. Tagging uses `rds:<region>:<acct>:db:<id>`.
- **No resource-level IAM for tagging APIs**: `ec2:CreateTags` and
  `rds:AddTagsToResource` do not support resource-scoped permissions.
  Enforcement is via the trust policy (who can assume the target role) plus
  the code-level account/role allowlists. A malicious pipeline-account
  compromise could still tag any resource those roles can see.
- **Single region per event**: events are processed in the region they report;
  the Lambda runs in one region and assumes roles there (clients are cached
  per account+region).
- **Conflicts are report-only** by design; there is no auto-remediation of
  wrong values (deliberate: never clobber someone else's tags).
- **No AWS integration tests here** (offline requirement). The AWS-facing
  code paths are covered by fakes implementing narrow SDK-shaped interfaces;
  a smoke test against a scratch account is recommended before production.
- **Cost/throughput**: one Lambda invocation per poll batch; very high event
  rates may need provisioned concurrency or batch-size tuning.

## Verified checks (this environment)

- `gofmt -l ./cmd ./internal` — clean
- `go vet ./...` — clean
- `go test -race -count=1 ./...` — all packages pass (parser fixtures, policy
  evaluation, config validation, error classification, end-to-end batch
  handling incl. concurrent duplicates and mixed success/failure)
- `make build` — Linux/arm64 Lambda zip produced
- `terraform fmt -recursive terraform` — applied, then `-check` clean
- `terraform init -backend=false && terraform validate` — pipeline module,
  target-role module, and example: all valid (providers resolved from the
  public registry; no AWS credentials used)
