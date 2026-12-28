# Tag Compliance Pipeline — CloudTrail / EventBridge / SQS / Go Lambda

A multi-account AWS tag compliance pipeline. CloudTrail API events for
resource creation are filtered by EventBridge, queued in SQS, and
consumed by a Go Lambda (AWS SDK v2) that tags the created resource with
`environment`, `managedby`, and `createdby`.

This repository is built and tested locally only. Nothing in it reads
AWS credentials from disk, contacts live AWS APIs, or deploys anything
without an explicit operator `terraform apply`.

## Architecture

```
 CloudTrail (management events, eventBridgeIntegration enabled)
        |
        v  "AWS API Call via CloudTrail" detail-type
 EventBridge rule (filter: aws.ec2 / aws.rds, eventSource
        |             ec2.amazonaws.com / rds.amazonaws.com,
        |             eventName RunInstances / CreateVolume /
        |             CreateDBInstance)
        v  (queue policy: only this rule may SendMessage)
 SQS main queue  --redrive after maxReceiveCount-->  SQS DLQ
        |
        v  Lambda event source mapping
        |  function_response_types = ["ReportBatchItemFailures"]
        |  batch_size = 10, maximum_concurrency = 5
 Go Lambda (provided.al2023, bootstrap binary)
        |
        +-- same account: execution role tags directly
        |
        +-- other account: sts:AssumeRole, allowlisted role only
              |
              v  EC2 CreateTags / RDS AddTagsToResource
            created EC2 instance / EBS volume / RDS DB instance
```

Flow per SQS message:

1. Parse the EventBridge event. The source account and region come
   from the envelope (`account` / `region`, falling back to
   `detail.awsRegion`).
2. Resolve the `environment` tag from the configured
   `account_environments` map (account ID -> `dev`, `qa`, or `prod`).
   Unmapped accounts are reported as batch-item failures so they
   retry and eventually reach the DLQ, rather than being tagged with a
   guessed environment.
3. For cross-account resources, check the allowlist
   (`role_by_account`). Only the exact listed role ARN for that
   account may be assumed; anything else is refused and logged.
4. Derive `createdby` from `userIdentity`:
   - `IAMUser` -> `userName`
   - `AssumedRole` -> `sessionContext.sessionName`, else the session
     segment of the `assumed-role/<role>/<session>` ARN, else the role name
   - `AWSService` -> `serviceName`
   - `Root` -> `root`
   - otherwise -> `userName`, session name, `principalId` last segment,
     or last ARN segment; empty if none is usable.
5. Extract created resource IDs: every entry of
   `responseElements.instancesSet.items[].instanceId` for
   `RunInstances` (multiple instances), `volumeId` for `CreateVolume`,
   and `DBInstance.DBInstanceIdentifier` for `CreateDBInstance`.
6. `Describe` each resource in its source account/region, evaluate its
   current tags, and (unless dry-run) apply only the missing desired
   tags. Existing valid tags are preserved; a desired key that already
   exists with a different value is a conflict: the existing value
   wins and the conflict is logged.

## Tag policy

| Tag | Source |
| --- | --- |
| `environment` | `account_environments` mapping for the source account (only `dev`, `qa`, `prod` are valid). |
| `managedby` | `MANAGED_BY` configuration (default `tag-compliance`). |
| `createdby` | Caller derived from the CloudTrail `userIdentity` (see above). |

- **Dry-run by default.** `DRY_RUN=true` (the Terraform default) means
  the Lambda only logs `dry_run_would_apply`; no tagging API is called.
  Flip it to `false` only after reviewing dry-run logs.
- **Preserve existing valid tags.** Only missing keys are applied.
  Conflicting keys are never overwritten; they are logged with
  `tag_conflict_preserved` including `existing` and `desired` values.
- **Auto Scaling managed instances are skipped.** An EC2 instance
  whose current tags include `aws:autoscaling:groupName` is not tagged
  (the ASG lifecycle owns its tags). The check is made at `Describe`
  time, not from the event.
- **Missing resources are skipped.** If the resource is gone by the
  time the Lambda runs (e.g. instance terminated immediately), the
  message is deleted with a `resource_missing` log, not retried.

## Retry semantics

The Lambda event source mapping uses
`function_response_types = ["ReportBatchItemFailures"]`. The handler
returns `BatchItemFailures` for only the failed messages in a batch;
successful messages in the same batch are deleted normally.

| Outcome | Batch failure? | Rationale |
| --- | --- | --- |
| Throttling / AWS service errors / `Describe` or `Apply` failures that are not "not found" | Yes | Transient; SQS redelivers after the visibility timeout (default 180 s, above the 60 s Lambda timeout). |
| Unknown account -> environment mapping | Yes | Retries in case a mapping is added; after `sqs_max_receive_count` (default 3) the message goes to the DLQ. |
| Malformed JSON / missing detail / missing account, region, or caller identity | No (deleted) | Permanent for this event; retrying cannot fix it. Logged as `malformed_event`. |
| Unsupported event (not one of the three creation APIs) | No | Filtered out by the handler as a safety net behind the EventBridge pattern. |
| Missing resource, ASG-managed instance, region not allowlisted, role not allowlisted, no resource IDs | No | Permanent decisions; logged and deleted. |
| Tag conflict | No | Existing value preserved; an operator must investigate. Logged as `tag_conflict_preserved`. |

Duplicate delivery is safe on two layers:

- Within one invocation, duplicate deliveries of the same event +
  resource are coalesced with a singleflight: the second delivery
  waits for the first and inherits its outcome, so `Apply` runs once.
- Across invocations, tagging is idempotent: a resource whose tags
  already match is a no-op (`already_compliant`).

Concurrency is bounded to five records in parallel within an
invocation (`MAX_CONCURRENCY`, validated 1-5), and the event source
mapping is also capped at `maximum_concurrency = 5` concurrent
invocations. The handler checks the invocation context before each
resource and returns early if it is cancelled.

All handler logging is structured JSON (`log/slog`) with fields
including `message_id`, `event_id`, `event_name`, `account`, `region`,
`service`, `resource_id`, and `dry_run`.

## Security

- **Queue policy:** only `events.amazonaws.com` may `SendMessage`, and
  only from the module's EventBridge rule ARN (`aws:SourceArn`).
- **Lambda execution role:** `sqs:ReceiveMessage/DeleteMessage/
  GetQueueAttributes` on the main queue only, `logs:*` on its own log
  group, and `sts:AssumeRole` only on the role ARNs in
  `role_by_account` (omitted entirely when that map is empty).
  Same-account EC2/RDS tagging is a separate, opt-in policy
  (`allow_same_account_tagging`).
- **Target-account role** (`create_target_role`): trusts only the
  execution account and is granted only the `Describe*` / tagging
  actions needed. EC2 and RDS tagging APIs cannot be resource-scoped,
  so those statements use `Resource = "*"`; the handler only ever
  describes/tags resources named by a filtered CloudTrail event.
  This residual breadth is a known limitation, not an oversight.

## Layout

```
cmd/lambda/main.go                 Lambda entrypoint (aws-lambda-go)
internal/config/                   Env config, validation, allowlists
internal/events/                   EventBridge/CloudTrail parsing, createdby
internal/tagging/                  Tag evaluation (preserve/conflict rules)
internal/handler/                  SQS batch handling, partial failures, concurrency
internal/awsclient/                Production SDK v2 TagClient + AssumeRole factory
fixtures/                          Realistic EventBridge event fixtures
scripts/build.sh                   Builds build/tag-compliance.zip (bootstrap)
terraform/modules/tag-compliance/  Reusable module (queue, DLQ, rule, Lambda, IAM, alarms)
terraform/examples/complete/       Concrete single-account example
Makefile                           Local-only verification targets
```

## Build and deploy

Local checks (no AWS contact):

```
make check          # go vet, go test -race ./..., build, terraform fmt, init+validate
# or individually:
gofmt -l .
go vet ./...
go test -race ./...
terraform fmt -recursive terraform
cd terraform/examples/complete && terraform init -backend=false && terraform validate
```

Build the Lambda artifact:

```
bash scripts/build.sh     # produces build/tag-compliance.zip
```

Deploy (operator action, not performed by this repo's tests):

1. Build the zip (`scripts/build.sh`) from the project root.
2. In each **target** account, deploy the module with
   `create_target_role = true` and `execution_account_id` set to the
   central account, using a provider for that account. Record the
   resulting `target_role_arn` output.
3. In the **central** account, deploy with `dry_run = true`,
   `account_environments` covering every source account, and
   `role_by_account` mapping each source account to its exact
   `TagComplianceRole` ARN.
4. `terraform plan`, then `terraform apply`.
5. Watch dry-run logs (`dry_run_would_apply`) and the
   `ApproximateAgeOfOldestMessage` alarm for a representative period.
6. Set `dry_run = false` and re-apply. Keep the DLQ alarms enabled.

`terraform init -backend=false` + `validate` succeed without a zip
because `source_code_hash` is omitted when the file is absent; plan
and apply require the built artifact.

## Tests

`go test -race ./...` runs offline only (no AWS calls, no credentials):

- `internal/events`: fixture parsing — multiple instances, assumed-role
  `createdby` (session name), EBS, RDS, malformed input, unsupported
  events, `createdby` fallbacks.
- `internal/tagging`: missing tags applied, valid existing tags
  preserved, conflicts preserved, fully compliant no-op.
- `internal/config`: dry-run default, environment/role validation,
  exact-match allowlist.
- `internal/handler` (fake `TagClient`): EC2 multiple instances, dry-run
  applies nothing, assumed-role/RDS and EBS tagging, **concurrent
  duplicate delivery applies each resource exactly once**, mixed batch
  (good + throttling + malformed -> only the throttling message is a
  batch failure), ASG skip, missing resource, conflict preservation,
  unknown account / disallowed role, cancelled context, and a
  20-record batch whose observed concurrency never exceeds 5.

## Limitations

- Only three creation APIs are handled: `RunInstances`,
  `CreateVolume`, `CreateDBInstance`. Resources created by other APIs,
  or before the EventBridge rule existed, are not backfilled.
- The pipeline depends on CloudTrail being delivered to EventBridge
  (`eventBridgeIntegration`); a trail without that setting produces
  no events and no errors from this system.
- Tagging happens asynchronously after creation. A resource that is
  deleted before the Lambda runs is reported missing and not tagged;
  a resource created and used immediately may be untagged briefly.
- `createdby` uses the session name for assumed roles. Session names
  are not globally unique identities; the log keeps the full event so
  the original ARN/principal is recoverable.
- Conflicts are preserved, not remediated. An operator must decide
  whether the existing tag or the policy value is authoritative.
- EC2/RDS tagging permissions use `Resource = "*"` because those APIs
  do not support resource-level conditions. The handler's behaviour is
  bounded by the EventBridge filter and the handler's own checks, not
  by IAM scoping.
- The module creates alarms but no dashboards or remediation
  automation; DLQ redrive is a manual operator step (below).
- A single `account_environments` / `role_by_account` set is used for
  all regions; regions are filtered only via `allowed_regions`.

## Operational recovery

- **DLQ non-empty (`tag-compliance-*-dlq-depth` alarm):** inspect the
  DLQ messages to find the failure class. Unknown-account mappings
  need a Terraform change (add the account to
  `account_environments` and, for cross-account, `role_by_account`);
  throttling usually clears on its own because tagging is idempotent.
  After fixing configuration, move DLQ messages back to the main
  queue (SQS `StartMessageMoveTask`, or a one-off re-send from the
  stored message bodies) — do not delete them before checking why
  they failed.
- **Tag conflicts:** search logs for `tag_conflict_preserved` with the
  resource ID. Decide which value is authoritative; if the policy
  should win, fix the source tagging (e.g. user-data, ASG launch
  template) — this pipeline will not overwrite it.
- **Missing resources:** expected for immediately terminated
  instances/volumes; verify with `resource_missing` logs only if a
  volume of them appears unexpectedly.
- **Rollback:** set `dry_run = true` and re-apply to stop all tagging
  immediately; disable the event source mapping to pause consumption
  without losing queued messages; the DLQ retains messages for 14
  days (configurable via `dlq_message_retention_seconds`).
