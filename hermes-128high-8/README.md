# AWS Multi-Account Tag Compliance Pipeline

Consumes CloudTrail API events (delivered via EventBridge to SQS), and
enforces required tags — `environment`, `managedby`, `createdby` — on
resources created by `RunInstances` (EC2), `CreateVolume` (EBS), and
`CreateDBInstance` (RDS) across multiple AWS accounts.

Go (AWS SDK v2) Lambda + reusable Terraform module + concrete multi-account
example. Everything below runs and is tested **fully offline** — no AWS
credentials, no live API calls, no deployment.

## Architecture

```
Account A/B/C ...                Pipeline account (111111111111)
┌────────────────┐
│ CloudTrail     │  management events
│  (org trail)   │────────────┐
└────────────────┘            ▼
                    ┌───────────────────┐   event pattern filter
                    │ EventBridge rule  │   (ec2/rds, 3 event names,
                    │ (custom bus)      │    optional account/region)
                    └─────────┬─────────┘
                              ▼
                    ┌───────────────────┐
                    │ SQS main queue    │◄──── redrive policy
                    │ + DLQ             │      (maxReceiveCount=5)
                    └─────────┬─────────┘
                              ▼  Event Source Mapping
                    ┌───────────────────────────────────┐
                    │ Lambda (Go, provided.al2023)      │
                    │  parse -> dedupe -> plan -> apply │
                    │  ReportBatchItemFailures          │
                    └───────┬───────────────┬───────────┘
                            │ same account  │ cross-account
                            ▼               ▼
                     EC2/RDS tag APIs   sts:AssumeRole
                     (own creds)        (allowlisted role only)
                                         -> tag APIs in target acct
```

### Components

| Path | Purpose |
|---|---|
| `cmd/tag-compliance-lambda/` | Lambda entrypoint (wiring only; no logic) |
| `internal/events/` | CloudTrail event parsing (bare + EventBridge `detail` envelope), caller identity, created-resource extraction, ASG detection |
| `internal/config/` | Env-var configuration with strict validation (account map, role allowlist, dry-run, concurrency) |
| `internal/tagging/` | Pure planning + application of tag policy; `TagClient` interface is the only seam |
| `internal/awsclient/` | The **only** package that touches AWS: SDK v2 EC2/RDS clients, STS assume-role, client caching, throttle classification |
| `internal/pipeline/` | Orchestration: parse -> dedupe -> plan -> apply, per-message status, audit records |
| `internal/sqsadapter/` | Lambda SQS event contract, partial batch failure reporting |
| `terraform/modules/tag-compliance-pipeline/` | Reusable infrastructure module |
| `terraform/examples/multi-account/` | Concrete 3-account example |
| `scripts/package-lambda.sh` | Cross-compiles + zips the Lambda artifact |
| `testdata/` | Realistic CloudTrail event fixtures used by the tests |

## Tag policy

For every resource created by a handled event, the pipeline computes the
required tag set:

| Tag | Source |
|---|---|
| `environment` | Enforced from the account mapping (`ENVIRONMENT_BY_ACCOUNT`), e.g. `333333333333 -> prod`. The event's own tags can never override it. |
| `managedby` | Event-supplied tag if present and valid, else `DEFAULT_MANAGED_BY`. |
| `createdby` | Derived from the caller identity: for assumed roles `assumed-role/<Role>/<session>` (from `userIdentity.arn`, falling back to `sessionContext.sessionIssuer`), for IAM users the username. |

Rules:

- **Existing valid tags are preserved** — the pipeline never removes or
  rewrites tags it does not own; `Name` and any other pre-existing tags are
  untouched.
- **Conflicts are reported, not overwritten by default** — if a resource
  already carries `environment=prod` but the account maps to `dev`, a
  `CONFLICTING_TAG_VALUE` violation is emitted and the tag is left alone.
  Set `OVERWRITE_CONFLICTS=true` to enforce instead.
- **Auto Scaling-managed instances are skipped** — any instance whose
  event tags carry `aws:autoscaling:groupName` is acked without tagging
  (the ASG/launch template owns its tagging).
- **Unknown accounts / non-allowlisted roles are violations** — a resource
  in an account absent from the mapping, or reachable only through a role
  not in `ALLOWED_CROSS_ACCOUNT_ROLES`, produces
  `UNKNOWN_ACCOUNT` / `ROLE_NOT_ALLOWLISTED` violations and is never tagged.
  The allowlist is **exact-match on the full role ARN**; there is no
  wildcard or suffix matching anywhere.
- **Dry-run by default** — `DRY_RUN=true` (the default) plans and logs what
  would be applied but never calls `CreateTags`/`AddTagsToResource`.

## Message handling and retry semantics

Each SQS message is classified into exactly one status:

| Status | Meaning | SQS behavior |
|---|---|---|
| `PROCESSED` | Handled (tagged, planned in dry-run, duplicate suppressed, failed API call, or unhandled event name) | Acked — removed from queue |
| `POISON` | Malformed/unparseable message or event with no resources | **Acked deliberately** — a poison message must never block the queue or burn redelivery budget. Logged at ERROR and written to the audit log for triage. |
| `RETRY` | Transient failure: AWS throttling, context cancellation/timeout, client resolution failure | Reported as a **batch item failure** (`ReportBatchItemFailures`) — only that message returns to the queue and is redelivered after the visibility timeout. |

Redrive: after `dlq_max_receive_count` (default 5) deliveries a message is
moved to the DLQ by the queue redrive policy. The DLQ policy denies
`SendMessage` from anyone except the redrive mechanism itself.

Duplicates: SQS is at-least-once. The Lambda keeps an in-memory dedupe cache
keyed by CloudTrail `eventID` (TTL-bounded). `CheckAndRecord` is atomic, so
when the same event is delivered to two concurrent workers exactly one wins
and tags exactly once. Even if the cache misses (cold start, evicted key),
`CreateTags`/`AddTagsToResource` are idempotent, so re-application is
harmless.

Partial batch failures: the Event Source Mapping uses
`function_response_types = ["ReportBatchItemFailures"]`. A batch of 10 where
3 throttle produces exactly 3 redeliveries; the 7 successes are acked in the
same invocation.

Concurrency: bounded at two levels — in-batch worker semaphore
(`MAX_CONCURRENCY`, default 5) and Lambda
`reserved_concurrent_executions` (default 5). All goroutines select on
`ctx.Done()`; a cancelled invocation reports its un-acked messages as
failures rather than losing them.

Failed API calls in CloudTrail (`errorCode` set, e.g. `AccessDenied`) are
acked: the resource was never created, so there is nothing to tag.

## Least privilege

- Lambda execution role: CloudWatch Logs (scoped to its own log group),
  SQS consume/delete/report on the pipeline queue only, and
  `sts:AssumeRole` **only** to the exact allowlisted role ARNs.
- `ec2:CreateTags` / `rds:AddTagsToResource` cannot be resource-scoped for
  resources created by other principals — AWS design constraint. The real
  control point is the target-account trust policy: `TagComplianceRole`
  trusts *only* the pipeline Lambda role, and only allowlisted ARNs can be
  assumed at all. Both directions are enforced (pipeline-side exact-match
  allowlist + target-side trust policy).
- Queue policy grants `sqs:SendMessage` to EventBridge scoped by
  `aws:SourceArn` = the filtering rule.

## Event filtering

The EventBridge rule matches only:

```json
{
  "source": ["aws.ec2", "aws.rds"],
  "detail-type": ["AWS API Call via CloudTrail"],
  "detail": {
    "eventSource": ["ec2.amazonaws.com", "rds.amazonaws.com"],
    "eventName": ["RunInstances", "CreateVolume", "CreateDBInstance"]
  }
}
```

with optional `accountId` / `awsRegion` narrowing
(`event_pattern_account_ids`, `event_pattern_regions`). Unrelated API calls
never reach the queue.

## Build, test, deploy

### Local (offline — everything below works without AWS access)

```sh
go build ./...
go vet ./...
go test -race ./...
gofmt -l .                       # should print nothing
terraform fmt -check -recursive terraform/
terraform -chdir=terraform/modules/tag-compliance-pipeline init -backend=false
terraform -chdir=terraform/modules/tag-compliance-pipeline validate
```

### Package the Lambda

```sh
./scripts/package-lambda.sh            # arm64 (default)
ARCH=x86_64 ./scripts/package-lambda.sh  # if lambda_architecture = "x86_64"
```

Produces `build/tag-compliance-lambda.zip` (binary `bootstrap`,
`provided.al2023`). **This must run before `terraform plan`** — the module's
`archive_file` data source reads the artifact.

### Deploy (requires AWS credentials — NOT performed by this project)

1. Pipeline account: `terraform apply` the module or the example.
2. Each target account: create `TagComplianceRole` trusting the pipeline
   Lambda role (template in
   `terraform/examples/multi-account/main.tf` comments), with tag-mutation
   permissions only. Its ARN must be added to
   `allowed_cross_account_roles`.
3. Point your organization CloudTrail at the EventBridge bus
   (`event_bus_name` output) or duplicate the rule against the default bus.
4. Review audit logs in dry-run, then set `dry_run = false`.

## Operational recovery

**DLQ non-empty (alarm fired):**

1. Inspect messages: each DLQ message body is the original CloudTrail event;
   the audit log line (search `component=audit`) for the same `eventID`
   carries the violation list and final status.
2. Common causes and fixes:
   - `ROLE_NOT_ALLOWLISTED` / trust policy missing in target account -> add
     the ARN to the allowlist or fix the trust policy, then redrive.
   - Repeated `RETRY` from persistent throttling -> check Lambda throttle
     alarm, consider raising reserved concurrency or lowering batch size.
3. Redrive: SQS console "Start redrive" from the DLQ to the main queue, or
   `aws sqs start-message-move-task --source-arn <dlq> --destination-arn <queue>`.
   Redrive is safe: tagging is idempotent and dedupe only suppresses
   *recent* duplicates.

**Stuck consumer (queue-depth alarm):** oldest-message-age grows when the
Lambda is erroring before acking. Check the Lambda errors alarm and CloudWatch
logs (`/aws/lambda/<name>`). Messages are never lost: visibility timeout
returns them to the queue.

**Bad config deploy:** configuration is validated at startup; an invalid
config exits before `lambda.Start`, so the ESM surfaces invoke errors rather
than silently misprocessing.

**Poison message triage:** poison messages are acked, so they exist only in
logs. Search `level=ERROR msg="poison message acked"` for the `messageId`,
then the preceding parse-failure record for the raw body.

## Limitations

- **Dedupe is per-Lambda-instance** (in-memory). Across instances/regions
  the same event may be planned twice; application is idempotent so the
  worst case is duplicate log entries. A DynamoDB-backed cache would make
  this global at the cost of a dependency.
- **Event-driven only**: resources tagged are those *created* via the three
  handled API calls. Pre-existing resources, and other create events
  (`RunTasks`, `CreateDBCluster`, ...), are out of scope — extend
  `internal/events` and the EventBridge pattern.
- **`createdby` reflects the CloudTrail caller**, which for
  service-linked/ASG paths is the service principal; ASG-managed instances
  are skipped for this reason.
- **RDS tagging uses the instance identifier** from the event; if the
  identifier is not resolvable at apply time (rare replication lag), the
  apply fails and the message is redelivered — by then the identifier
  resolves.
- **Region resolution** comes from the event's `awsRegion`; global services
  and us-east-1 fallback behavior of some SDKs are not special-cased.
- **No drift detection**: this is an event-time compliance gate, not a
  continuous scanner. For drift, run a separate periodic `TagPolicy`
  evaluation over an inventory (the pure `tagging.Plan` logic is reusable).
- **Terraform state**: examples use local state only (`init -backend=false`
  is all this project exercises). Production should use a remote, locked
  backend.

## Verification performed (this workspace)

- `gofmt -l .` — clean
- `go vet ./...` — clean
- `go test -race ./...` — all packages pass, including:
  concurrent duplicate delivery (8x same eventID, exactly one apply),
  mixed success/failure batches, throttle -> RETRY mapping, cancellation,
  malformed-message ack, concurrency cap enforcement (max in-flight <= 5),
  dry-run no-mutation, ASG skip, conflict report-and-preserve, unknown
  account / role allowlist rejection, TTL dedupe semantics.
- `terraform fmt -recursive` / `terraform init -backend=false` /
  `terraform validate` — module and example both valid.
- `./scripts/package-lambda.sh` — produces the Lambda zip.
- No AWS credentials were read, no live AWS API was contacted, nothing was
  deployed.