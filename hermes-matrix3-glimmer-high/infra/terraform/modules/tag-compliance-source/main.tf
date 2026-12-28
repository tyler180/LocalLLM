locals {
  rule_name = "${var.name_prefix}-cloudtrail-events"
}

# Filter at the source: only successful CloudTrail management calls for
# the three handled event types are forwarded. Failed API calls carry
# errorCode, so the handler never sees them (it also skips them
# defensively if a rule is edited).
resource "aws_cloudwatch_event_rule" "tag_compliance" {
  name        = local.rule_name
  description = "Forward EC2/RDS creation CloudTrail events to the central tag-compliance queue."
  event_pattern = jsonencode({
    "source"      = ["aws.ec2", "aws.rds"]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = var.event_names
      errorCode = [{ exists = false }]
    }
  })
}

# Cross-account SQS targets require a role the EventBridge event bus
# assumes to SendMessage. The role can only send to the target queue,
# and only from this source account.
resource "aws_iam_role" "eventbridge_to_sqs" {
  name = "${var.name_prefix}-eventbridge-to-sqs"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "eventbridge.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "eventbridge_to_sqs" {
  name = "${var.name_prefix}-eventbridge-to-sqs"
  role = aws_iam_role.eventbridge_to_sqs.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "sqs:SendMessage"
      Resource = var.target_queue_arn
      Condition = {
        StringEquals = {
          "aws:SourceAccount" = var.source_account_id
        }
      }
    }]
  })
}

resource "aws_cloudwatch_event_target" "queue" {
  rule      = aws_cloudwatch_event_rule.tag_compliance.name
  target_id = "central-sqs"
  arn       = var.target_queue_arn
  role_arn  = aws_iam_role.eventbridge_to_sqs.arn
}
