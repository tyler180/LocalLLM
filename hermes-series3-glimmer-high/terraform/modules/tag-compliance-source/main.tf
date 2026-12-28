# Source-account module: deployed once per workload account. It creates
#   1. a role the central Lambda assumes to tag resources here, and
#   2. an EventBridge rule that forwards CloudTrail API events for the
#      three supported operations to the central SQS queue.
#
# CloudTrail -> EventBridge delivery is configured in the AWS console /
# CloudTrail itself (the event data store / trail must log API events
# and be configured for EventBridge delivery, or use the CloudTrail
# event-data-store integration). The rule below assumes CloudTrail API
# events are already arriving on this account's default event bus.

locals {
  # The region is taken from the provider configuration at plan time.
  region = data.aws_region.current.name
}

data "aws_region" "current" {}
data "aws_caller_identity" "current" {}

# ---------------------------------------------------------------------------
# Cross-account role: only the central account may assume it, and only
# to tag EC2 instances/volumes and RDS instances in this account.
# ---------------------------------------------------------------------------

resource "aws_iam_role" "tag_compliance" {
  name = var.role_name

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::${var.central_account_id}:root" }
      Action    = "sts:AssumeRole"
      Condition = var.external_id != "" ? {
        StringEquals = { "sts:ExternalId" = var.external_id }
      } : null
    }]
  })

  tags = var.tags
}

resource "aws_iam_role_policy" "tag_compliance" {
  name = "${var.name_prefix}-tag"
  role = aws_iam_role.tag_compliance.id

  # Least privilege: describe (to read existing tags / resolve the RDS
  # ARN) and tag only, scoped to instance and volume ARNs in this
  # account+region. RDS tagging is scoped to db ARNs; DescribeDBInstances
  # cannot be resource-scoped by the API, so it is granted on "*".
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "EC2ReadAndTag"
        Effect = "Allow"
        Action = [
          "ec2:DescribeInstances",
          "ec2:DescribeVolumes",
          "ec2:CreateTags",
        ]
        Resource = [
          "arn:aws:ec2:${local.region}:${data.aws_caller_identity.current.account_id}:instance/*",
          "arn:aws:ec2:${local.region}:${data.aws_caller_identity.current.account_id}:volume/*",
        ]
      },
      {
        Sid      = "RDSRead"
        Effect   = "Allow"
        Action   = "rds:DescribeDBInstances"
        Resource = "*"
      },
      {
        Sid    = "RDSTag"
        Effect = "Allow"
        Action = [
          "rds:AddTagsToResource",
          "rds:RemoveTagsFromResource",
        ]
        Resource = "arn:aws:rds:${local.region}:${data.aws_caller_identity.current.account_id}:db:*"
      },
    ]
  })
}

# ---------------------------------------------------------------------------
# EventBridge: filter CloudTrail API events to the supported operations
# and forward them to the central queue. Failed API calls (errorCode
# present) are excluded: there is no resource to tag.
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "api_events" {
  name        = "${var.name_prefix}-api-events"
  description = "Forward CloudTrail RunInstances, CreateVolume and CreateDBInstance events to the central tag-compliance queue."

  event_pattern = jsonencode({
    "detail-type" = ["AWS API Call via CloudTrail"]
    source        = ["aws.ec2", "aws.rds"]
    detail = {
      eventSource = ["ec2.amazonaws.com", "rds.amazonaws.com"]
      eventName   = ["RunInstances", "CreateVolume", "CreateDBInstance"]
      errorCode = [{
        exists = false
      }]
    }
  })

  tags = var.tags
}

resource "aws_cloudwatch_event_target" "queue" {
  rule      = aws_cloudwatch_event_rule.api_events.name
  target_id = "central-queue"
  arn       = var.queue_arn

  # No input_transformer: EventBridge delivers the full event envelope
  # (version/id/detail-type/source/detail) to the SQS queue, which is
  # exactly the shape the Lambda unwraps. Cross-account delivery is
  # authorized by the queue policy in the central module.
}
