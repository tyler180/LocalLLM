# Multi-Account Tag Compliance Pipeline

CloudTrail API events delivered through EventBridge to SQS, consumed by a
Go Lambda (AWS SDK v2) that enforces required tags on newly created
resources in multiple accounts.

## Architecture

```
source accounts (EC2 / EBS / RDS)
  RunInstances, CreateVolume, CreateDBInstance
        |  CloudTrail (AWS API Call via CloudTrail)
        v
EventBridge rule  -- event_pattern filters source, detail-type,
                     eventSource, eventName, readOnly=false
        |  (full event passed through)
        v
SQS main queue  -- visibility timeout > Lambda timeout,
                   redrive_policy -> DLQ after max_receive_count
        |  event source mapping, batch 10, ReportBatchItemFailures
        v
Go Lambda (provided.al2023, bootstrap binary)
  1. Parse the EventBridge event: resources, source account, region,
     createdby from userIdentity (assumed-role callers use the session
     issuer user name, falling back to the assumed-role name).
  2. Environment is taken only from the configured account->dev/qa/prod
     mapping; an unmapped account fails the record.
  3. Assume an allowlisted role in the source account (first allowlisted
     role for that account), cached per account+region in the container.
  4. Inspect current tags (EC2 DescribeInstances, EBS DescribeVolumes,
     RDS ListTagsForResource).
  5. Auto Scaling managed EC2 instances (aws:autoscaling:groupName tag)
     are skipped. Existing tags with a different value are preserved
     and reported as conflicts; only missing keys are written.
  6. Dry-run (default) logs a plan and writes nothing.
```

Tag enforcement: `environment` (from the account mapping), `managedby`
(configured, default `tag-compliance`), `createdby` (derived caller).

## Layout

- `cmd/lambda/main.go` - Lambda entry point; builds config from
  environment variables and starts the handler.
- `internal/config` - env parsing and validation (dry-run default,
  account environments, role allowlist, concurrency <= 5).
- `internal/event` - EventBridge/CloudTrail event parsing, resource
  extraction (including multi-instance RunInstances), createdby
  derivation.
- `internal/handler` - SQS batch processing, bounded concurrency (5),
  per-record partial-failure reporting, duplicate suppression,
  conflict detection, retryable-call handling.
- `internal/retry` - exponential backoff with jitter; throttling /
  429 / 503 detection.
- `internal/awsclient` - production AWS SDK v2 clients, cross-account
  AssumeRole, EC2/EBS/RDS inspect and tag writes.
- `terraform/modules/tag-compliance` - reusable central pipeline:
  EventBridge rule, SQS + DLQ, queue policy, Lambda, event source
  mapping, least-privilege Lambda role, CloudWatch alarms.
- `terraform/modules/cross-account-role` - role in a source account,
  trusted only by the central account.
- `terraform/examples/basic` - concrete example (placeholder account
  IDs: 111/222/333 dev/qa/prod, central 999999999999).
- `testdata/` - realistic EventBridge/CloudTrail fixtures.
- `scripts/build.sh` - builds `build/artifact.zip` (linux/amd64
  `bootstrap`).

## Build and test (offline)

```
go test -race ./...
go vet ./...
gofmt -l .                 # expect no output
sh scripts/build.sh        # writes build/artifact.zip
```

No AWS credentials are needed for tests: handler tests use fake
taggers. No live AWS API is contacted by the test suite or the build.

## Deploy (operator steps)

1. In each source account, apply `modules/cross-account-role` with
   `source_account_id` = that account and `central_account_id` = the
   Lambda account. Note the resulting role ARNs.
2. Build: `sh scripts/build.sh`.
3. Apply `terraform/examples/basic` (or your own root module using
   `modules/tag-compliance`), with real account IDs and role ARNs,
   `dry_run = true` first.
4. Verify dry-run CloudWatch Logs: look for `dry-run: would apply tags`
   entries and conflict warnings. Confirm environment values match the
   account mapping.
5. Set `dry_run = false` and re-apply. Watch the DLQ depth and Lambda
   error alarms.

Terraform in this repository was validated with
`terraform init -backend=false` + `terraform validate` only. No plan,
apply, or live AWS call was performed during development.

## Retry and failure semantics

- Records are processed concurrently, at most 5 at a time. A record
  that fails is reported in `batchItemFailures` so the event source
  mapping deletes only the successful records; failed records stay in
  the queue and are redelivered until `max_receive_count`, then move
  to the DLQ.
- Inspect and tag writes retry up to `max_attempts` (default 4) with
  exponential backoff and jitter, but only for transient errors:
  throttling, request limits, 429, 503, service unavailability.
  Context cancellation aborts immediately. Non-retryable errors
  (AccessDenied, invalid parameter, a resource that does not exist)
  fail the record without retrying the API call.
- A resource that is not yet visible can fail a record; SQS redelivery
  is the backstop, and eventual consistency is handled by the DLQ
  rather than by guessing.
- Malformed events, events with no resource IDs, unsupported event
  names, unmapped accounts and missing allowlisted roles fail the
  record (they land in the DLQ after redrive, for inspection) instead
  of being silently dropped.
- Duplicate delivery of the same `eventID` is suppressed within a
  Lambda container. Tagging itself is idempotent (a re-delivery finds
  the tags already present), so duplicates after a container restart
  are safe.
- Conflicting existing tags are never overwritten; the conflict is
  logged as a structured `tag conflicts preserved existing values`
  warning and the record still succeeds.

## Operational recovery

- DLQ depth > 0 alarm: inspect the DLQ messages, fix the root cause
  (unmapped account, missing cross-account role, permission, or a
  persistently missing resource), then redrive the DLQ back to the
  main queue (`aws sqs start-message-move-task` or the console).
  Do not redrive until the cause is fixed, or the messages will
  return to the DLQ.
- Queue age alarm: the Lambda is falling behind - check Lambda errors,
  throttling in source accounts, and batch/concurrency settings.
- Tag conflicts: they are informational. If a resource legitimately
  needs a different environment, change the account mapping (the
  source of truth) rather than editing the tag by hand; existing tags
  are preserved by design.
- Dry-run is the safe default for any new account: add the account to
  the mapping and role allowlist with dry-run on, verify logs, then
  enable writes.

## Limitations

- Only `RunInstances`, `CreateVolume` and `CreateDBInstance` are
  handled. Other resource types (and EC2 instances created via
  `RunInstances` that are later replaced) are out of scope.
- Tagging happens after the API call returns via EventBridge; there
  is a delay between resource creation and tagging, and resources can
  exist untagged in the interim.
- RDS tagging uses `AddTagsToResource` / `ListTagsForResource` on the
  DB instance identifier. Resources that are not yet visible to those
  APIs fail and rely on SQS redelivery / DLQ inspection.
- The cross-account role policy uses `Resource = "*"` because these
  APIs take resource IDs / identifiers that cannot be reliably
  scoped in a policy condition. The handler only ever writes the
  three compliance tags and never overwrites existing values.
- Duplicate suppression is process-local; cross-invocation duplicates
  rely on idempotent tagging.
- Assumed-role credentials are cached per account+region for the
  container lifetime (900s session). A container that outlives a
  session will re-assume on the next request only if the cached
  client errors; in practice SDK retries and SQS redelivery cover
  this, but operators should watch for `AccessDenied` / expired-token
  errors in logs.
- This project was developed and verified locally only. It has not
  been deployed against a real AWS account.
