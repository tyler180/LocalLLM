AWS multi-account tag compliance pipeline

Architecture

  CloudTrail API events (ec2 RunInstances, ec2 CreateVolume, rds
  CreateDBInstance) -> EventBridge rules (one per source+eventName pair, so
  no cross-product over-matching) -> SQS queue -> Go Lambda (AWS SDK v2,
  go1.x) -> STS AssumeRole into each source account (allowlisted roles
  only) -> EC2 CreateTags / RDS AddTagsToResource.

  The Lambda sets environment (from the configured account->environment
  mapping, not from the event), managedby (config default, preserved if
  already set) and createdby (derived from userIdentity: sessionIssuer
  userName for assumed roles, else principalId prefix, else ARN, else
  account). Existing non-empty values are preserved; an existing
  environment that disagrees with the mapping is preserved and logged as
  a conflict. Auto Scaling managed instances (AWSService/autoscaling
  caller, or the aws:autoscaling:groupName tag) are skipped.

  Dry-run is the default (dry_run=true / DRY_RUN unset): the Lambda reads
  current tags and logs the planned tags without writing. Set
  dry_run=false to enforce.

Failure and retry semantics

  - Batch handling: the event source mapping uses ReportBatchItemFailures.
    A record that fails is returned in BatchItemFailures, stays on the
    queue, and is redriven up to max_receive_count (default 3) times before
    landing in the DLQ (14-day retention). Successful records in the same
    batch are deleted.
  - Throttling (Throttling / RequestLimitExceeded / TooManyRequests /
    ServiceUnavailable) on GetTags/ApplyTags is retried up to max_retries
    with exponential backoff and jitter, respecting context cancellation.
    Other errors fail the record immediately.
  - Malformed JSON, unsupported events, unmapped accounts, missing
    allowlisted roles and not-found resources fail the record (redrive,
    then DLQ). Duplicate deliveries (same account/region/kind/id) are
    deduplicated in-process with a per-key mutex; a duplicate that arrives
    after processing is a success no-op.
  - Concurrency is bounded to 5 in-flight messages (semaphore). Context
    cancellation fails pending records instead of processing them.

Security

  - Lambda execution role: sts:AssumeRole only on the configured role
    ARNs, ec2/rds read+tag, sqs access to its own queue, logs.
  - Per-account TagCompliance role: ec2/rds read+tag only, assumable by
    the hub account. Queue policy allows SendMessage from EventBridge and
    the hub account only.
  - The factory validates that each role ARN belongs to its account and
    refuses unlisted accounts before any AssumeRole call.

Layout

  main.go                  Lambda entrypoint (SQS -> processor)
  internal/tagging/        Parsing, policy, batch processing, tests
  internal/client/         AWS SDK v2 EC2/RDS/STS adapters
  fixtures/                Realistic EventBridge-wrapped CloudTrail events
  terraform/               Hub module (queues, rules, Lambda, IAM, alarms)
  terraform/examples/complete/  Concrete example (dry-run, example IDs)
  scripts/build.sh         Builds build/function.zip locally

Build and test (offline)

  gofmt -l .
  go vet ./...
  go test -race ./...
  terraform fmt -recursive
  terraform -chdir=terraform init -backend=false
  terraform -chdir=terraform validate
  scripts/build.sh          # produces build/function.zip, no AWS calls

Deploy (operator action, not done here)

  1. scripts/build.sh
  2. terraform -chdir=terraform/examples/complete init
  3. terraform -chdir=terraform/examples/complete plan
  4. Review, then apply. Verify dry-run logs show planned tags before
     flipping dry_run=false.

Operational recovery

  - DLQ non-empty: inspect DLQ messages (SQS console / sqs receive), fix
    the cause (unmapped account, missing role, bad event shape), then
    redrive: use the queue's redrive policy by moving messages back to the
    main queue, or re-apply with a corrected configuration. Messages that
    fail again return to the DLQ.
  - Lambda errors / DLQ depth / oldest-message age alarms fire to the
    configured SNS topic when alarm_email is set.
  - A resource that was not found at event time fails its record; if the
    resource exists later, redrive the DLQ message or re-trigger from
    CloudTrail lookup.
  - Duplicates are safe: re-delivery after a successful write is a no-op.

Limitations

  - In-process dedup only; a restart loses the seen-set, but re-writing
    the same desired tags is idempotent.
  - createdby is a best-effort identity string, not a verified principal;
    it is only set when absent.
  - The hub EventBridge rule observes CloudTrail events in the hub
    account only unless source accounts forward their events (e.g. via
    event bus federation / a per-account rule publishing to the hub
    queue). Wiring per-account rules is deployment-specific and is not
    part of this module.
  - RDS tagging uses the DBInstanceIdentifier (or ARN) as ResourceName.
  - No credentials were read and no AWS APIs were called while building
    or testing this project; all tests use fake clients.
