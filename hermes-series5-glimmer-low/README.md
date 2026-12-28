AWS multi-account tag compliance pipeline

Architecture
  CloudTrail (management events, EventBridge logging enabled in each
  source account/region)
    -> EventBridge rule (detail-type "AWS API Call via CloudTrail";
       sources aws.ec2/aws.rds; eventName RunInstances, CreateVolume,
       CreateDBInstance)
    -> SQS queue (visibility timeout 120s; redrive to a DLQ after
       maxReceiveCount=5)
    -> Go Lambda (SQS event source mapping, batch 10,
       FunctionResponseTypes=["ReportBatchItemFailures"])
    -> Lambda assumes the allowlisted role in the *source* account and
       tags EC2 instances/volumes and RDS DB instances via AWS SDK v2.

  The handler derives the source account from userIdentity.accountId
  (fallback recipientAccountId) and the region from detail.awsRegion.
  It derives createdby from userIdentity: for AssumedRole callers the
  session issuer (role name, e.g. "Deployer"); otherwise principalId.
  environment comes from the configured account->environment mapping
  (dev/qa/prod); managedby is configured (default "tag-compliance").
  Only missing required tags are added. Existing valid tags are
  preserved; an existing non-empty managed key whose value differs from
  the desired value is a conflict: it is logged, never overwritten, and
  the message is reported as failed. Instances carrying
  aws:autoscaling:groupName are skipped (Auto Scaling manages them).

  DRY_RUN defaults to true. Set DRY_RUN=false only after inspecting
  dry-run logs ("dry-run would add tags").

  Concurrency is bounded to 5 in-flight messages inside the handler.
  Throttling errors are retried with exponential backoff plus jitter
  (max attempts from MAX_ATTEMPTS, default 4). Missing resources
  (NotFound) are logged and treated as success: retrying cannot
  resurrect them. Malformed messages, unsupported events, unknown
  accounts/roles and conflicts are returned as batchItemFailures, so
  only those messages are retried by SQS and eventually land in the DLQ.
  Duplicate deliveries of the same EventBridge event ID within one
  invocation are processed once. All processing is logged as structured
  JSON (slog) with event_id, resource, account and region.

  Retry semantics summary: handler-level throttling retries happen
  immediately with backoff; anything returned as a batch item failure is
  retried by SQS up to maxReceiveCount, then moved to the DLQ. Messages
  that succeed (including skips: Auto Scaling, missing resource,
  already compliant, dry-run) are deleted from the queue.

IAM
  Lambda role: logs on its own log group, ReceiveMessage/DeleteMessage/
  GetQueueAttributes on this queue only, and sts:AssumeRole restricted
  to the allowlisted role ARNs in the roles map. The cross-account role
  (one per source account) must trust the Lambda execution role and
  carry only: ec2:DescribeInstances, ec2:DescribeVolumes, ec2:CreateTags,
  rds:DescribeDBInstances, rds:ListTagsForResource,
  rds:AddTagsToResource (see terraform/examples/basic/
  cross_account_role_policy.json). The SQS queue policy allows only the
  module's EventBridge rule (events.amazonaws.com, aws:SourceArn
  condition) to send messages.

Build and deploy (local build, no AWS calls until deploy)
  scripts/build.sh            # produces build/bootstrap.zip
  cd terraform/examples/basic
  terraform init
  terraform plan              # review; DRY_RUN defaults true
  terraform apply             # deploy
  # Then set dry_run=false in the example (or the module call) and
  # re-apply once dry-run logs look correct.

  Before deploying, in each source account and region, enable a
  CloudTrail trail with EventBridge logging (management events) so
  CloudTrail API events reach EventBridge, and create the
  tag-compliance role in that account.

Tests (offline; no AWS credentials, no network)
  go test -race ./...
  gofmt -l . ; go vet ./...
  terraform fmt -recursive ; terraform init -backend=false ;
  terraform validate (in terraform/examples/basic)

Operational recovery
  - DLQ alarm fires: inspect DLQ messages. Common causes: malformed
    events, unknown account/role mapping, tag conflicts, or repeated
    throttling. Fix configuration, then redrive: move DLQ messages back
    to the main queue (SQS "Redrive" action) or replay with
    scripts/redrive.sh (not required: the console/API redrive is
    sufficient). Messages that were conflicts stay failed until the
    existing tag is corrected by its owner.
  - Lambda errors alarm: check CloudWatch Logs for the structured
    errors (parse failed, GetTags failed, PutTags failed). Most are
    transient throttling; the handler retries throttling in-process and
    SQS retries the rest.
  - A resource that was created but never tagged: the original event
    may already be deleted. Re-enqueue a synthetic EventBridge event
    for that resource or run a one-off DescribeTags-based sweep; the
    handler is idempotent because already-compliant resources are
    no-ops.

Limitations
  - Only RunInstances, CreateVolume and CreateDBInstance are handled;
    other resource types (S3, Lambda, etc.) are out of scope.
  - createdby for assumed-role callers uses the session issuer name;
    it does not distinguish multiple sessions of the same role.
  - RDS tagging resolves the DB instance identifier to an ARN via
    DescribeDBInstances; identifier-based tagging requires the instance
    to exist at handling time.
  - Duplicate suppression is per-invocation only. Redeliveries in later
    invocations are harmless because enforcement is idempotent
    (already-compliant resources are no-ops).
  - No AWS integration tests are included: all tests use in-memory
    fakes. SDK wiring (AssumeRole, EC2/RDS calls) is not exercised
    against live AWS in this project.
  - Assumed-role credentials are cached per account:region for the
    lifetime of the Lambda execution environment; a 15-minute
    duration is requested, so a long-lived environment may eventually
    use expired credentials until it recycles. Monitor AssumeRole
    failures in logs if this matters for your environment.
