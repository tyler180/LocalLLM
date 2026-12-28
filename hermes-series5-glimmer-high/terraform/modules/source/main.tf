terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
}

# EventBridge rules live in the SOURCE account: CloudTrail events for
# ec2.amazonaws.com / rds.amazonaws.com are only visible here. The rule
# filters on eventSource + eventName so unrelated API calls never reach
# the queue. The whole CloudTrail envelope is forwarded (EventBridge ->
# SQS target passes the event as-is); the Lambda parses detail.*.
resource "aws_cloudwatch_event_rule" "ec2" {
  name_prefix = "${var.name_prefix}-ec2-"
  description = "Forward EC2 RunInstances/CreateVolume CloudTrail events to the central tag-compliance queue."

  event_pattern = jsonencode({
    source        = ["aws.ec2"]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = ["ec2.amazonaws.com"]
      eventName   = var.event_names_ec2
    }
  })
}

resource "aws_cloudwatch_event_rule" "rds" {
  name_prefix = "${var.name_prefix}-rds-"
  description = "Forward RDS CreateDBInstance CloudTrail events to the central tag-compliance queue."

  event_pattern = jsonencode({
    source        = ["aws.rds"]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = ["rds.amazonaws.com"]
      eventName   = var.event_names_rds
    }
  })
}

resource "aws_cloudwatch_event_target" "ec2_queue" {
  rule      = aws_cloudwatch_event_rule.ec2.name
  target_id = "central-queue"
  arn       = var.central_queue_arn
}

resource "aws_cloudwatch_event_target" "rds_queue" {
  rule      = aws_cloudwatch_event_rule.rds.name
  target_id = "central-queue"
  arn       = var.central_queue_arn
}

# Cross-account role assumed by the central Lambda. Trust is pinned to
# the central Lambda role ARN (not the whole central account), so other
# principals in the central account cannot assume it.
resource "aws_iam_role" "tag_compliance" {
  name = var.role_name

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Principal = {
        AWS = var.central_lambda_role_arn
      }
      Action = "sts:AssumeRole"
      Condition = {
        StringEquals = {
          "aws:PrincipalArn" = var.central_lambda_role_arn
        }
      }
    }]
  })
}

# Only the read/tag operations the Lambda needs. Resource is * because
# ec2:CreateTags and rds:AddTagsToResource do not support resource-level
# permissions for arbitrary instance/volume/DB identifiers; the guardrail
# is the narrow action list plus the pinned trust above.
resource "aws_iam_role_policy" "tag_compliance" {
  name = var.role_name
  role = aws_iam_role.tag_compliance.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = [
        "ec2:DescribeInstances",
        "ec2:DescribeVolumes",
        "ec2:CreateTags",
        "rds:ListTagsForResource",
        "rds:AddTagsToResource",
      ]
      Resource = "*"
    }]
  })
}
