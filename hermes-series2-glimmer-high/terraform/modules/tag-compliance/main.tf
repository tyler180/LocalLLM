# tag-compliance module
#
# Pipeline: CloudTrail API events -> EventBridge rule -> SQS -> Lambda
# (partial batch response) with a DLQ/redrive for poison messages.
#
# Prerequisites outside this module:
#   1. A (preferably organization) CloudTrail trail in each source
#      account configured to send events to EventBridge. CloudTrail
#      events arrive at EventBridge with detail-type
#      "AWS API Call via CloudTrail"; this module only filters them.
#   2. A role in each cross-account source account trusting the Lambda's
#      account, whose ARN is listed in cross_account_role_arns and
#      role_by_account.
#   3. A built Lambda zip (scripts/build.sh) before `terraform apply`.
#
# The Lambda runs in the "own" account. It reads tags, then writes only
# missing required tags (environment/managedby/createdby) and preserves
# existing valid tags, logging conflicts. DRY_RUN defaults to true.

locals {
  name = "${var.name_prefix}-tag-compliance"

  event_pattern = jsonencode({
    source        = ["aws.ec2", "aws.rds"]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = var.event_names
    }
  })
}

# ---------------------------------------------------------------------
# DLQ first: the main queue's redrive policy references it.
# ---------------------------------------------------------------------
resource "aws_sqs_queue" "dlq" {
  name                       = "${local.name}-dlq"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = 1209600 # 14 days, the maximum
  tags                       = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-queue"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = 1209600
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
  tags = var.tags
}

# Only EventBridge may send to the main queue, and only from the rule
# created by this module. No other principal can inject messages.
data "aws_iam_policy_document" "queue_policy" {
  statement {
    sid    = "AllowEventBridgeSend"
    effect = "Allow"
    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }
    actions   = ["sqs:SendMessage"]
    resources = [aws_sqs_queue.main.arn]
    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.api_calls.arn]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_policy.json
}

# ---------------------------------------------------------------------
# EventBridge filtering
# ---------------------------------------------------------------------
resource "aws_cloudwatch_event_rule" "api_calls" {
  name          = "${local.name}-rule"
  description   = "Forward supported CloudTrail API events to the tag-compliance queue."
  event_pattern = local.event_pattern
  tags          = var.tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule      = aws_cloudwatch_event_rule.api_calls.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
  # SQS targets need no input transformer: the raw EventBridge envelope
  # is the message body the Lambda parses.
}

# ---------------------------------------------------------------------
# Lambda
# ---------------------------------------------------------------------
resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

resource "aws_iam_role" "lambda" {
  name = "${local.name}-lambda-role"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Principal = {
        Service = "lambda.amazonaws.com"
      }
      Action = "sts:AssumeRole"
    }]
  })
  tags = var.tags
}

# Least privilege for the own-account work: SQS on this queue only,
# logs on this log group only, and read/write tags via EC2/RDS.
# ec2:CreateTags and rds:AddTagsToResource cannot be scoped to
# individual resources in a useful way; the blast radius is bounded by
# the allowlisted AssumeRole, dry-run-by-default, and structured
# logging, not by resource-level IAM conditions.
data "aws_iam_policy_document" "lambda" {
  statement {
    sid    = "SQSPolling"
    effect = "Allow"
    actions = [
      "sqs:ReceiveMessage",
      "sqs:DeleteMessage",
      "sqs:GetQueueAttributes",
      "sqs:ChangeMessageVisibility",
    ]
    resources = [aws_sqs_queue.main.arn]
  }

  statement {
    sid    = "LogGroup"
    effect = "Allow"
    actions = [
      "logs:CreateLogGroup",
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  statement {
    sid    = "TagOwnAccount"
    effect = "Allow"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
      "ec2:CreateTags",
      "rds:DescribeDBInstances",
      "rds:ListTagsForResource",
      "rds:AddTagsToResource",
    ]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${local.name}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

# Cross-account AssumeRole, restricted to the allowlisted role ARNs.
resource "aws_iam_role_policy" "cross_account" {
  count = length(var.cross_account_role_arns) > 0 ? 1 : 0
  name  = "${local.name}-cross-account"
  role  = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid      = "AssumeAllowlistedRoles"
      Effect   = "Allow"
      Action   = "sts:AssumeRole"
      Resource = var.cross_account_role_arns
    }]
  })
}

resource "aws_lambda_function" "tag_compliance" {
  function_name = local.name
  description   = "Apply environment/managedby/createdby tags to newly created EC2, EBS and RDS resources."
  filename      = var.lambda_zip_path
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = var.lambda_architectures
  role          = aws_iam_role.lambda.arn
  timeout       = var.lambda_timeout_seconds
  memory_size   = var.lambda_memory_size
  publish       = true
  tags          = var.tags

  environment {
    variables = {
      DRY_RUN                    = tostring(var.dry_run)
      TAG_MANAGED_BY             = var.managed_by
      TAG_OWN_ACCOUNT_ID         = var.own_account_id
      TAG_ENVIRONMENT_BY_ACCOUNT = jsonencode(var.environment_by_account)
      TAG_ROLE_BY_ACCOUNT        = jsonencode(var.role_by_account)
      TAG_MAX_RETRIES            = tostring(var.max_retries)
      TAG_MAX_CONCURRENCY        = tostring(var.max_concurrency)
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]
}

resource "aws_lambda_permission" "allow_sqs" {
  statement_id  = "AllowSQSPolling"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.tag_compliance.function_name
  principal     = "sqs.amazonaws.com"
  source_arn    = aws_sqs_queue.main.arn
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn = aws_sqs_queue.main.arn
  function_name    = aws_lambda_function.tag_compliance.arn
  batch_size       = var.batch_size
  # Partial batch response: only BatchItemFailures are returned to SQS
  # for redelivery; successful items in the same batch are deleted.
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_batching_window_in_seconds = var.maximum_batching_window_seconds
  enabled                            = true

  scaling_config {
    maximum_concurrency = var.lambda_scaling_max_concurrency
  }
}

# ---------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------
resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${local.name}-dlq-not-empty"
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Sum"
  threshold           = 1
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  ok_actions          = var.alarm_actions
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${local.name}-queue-oldest-message-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 300
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${local.name}-lambda-errors"
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 60
  statistic           = "Sum"
  threshold           = 1
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  dimensions = {
    FunctionName = aws_lambda_function.tag_compliance.function_name
  }
}

resource "aws_cloudwatch_metric_alarm" "lambda_throttles" {
  alarm_name          = "${local.name}-lambda-throttles"
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 1
  metric_name         = "Throttles"
  namespace           = "AWS/Lambda"
  period              = 60
  statistic           = "Sum"
  threshold           = 1
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  dimensions = {
    FunctionName = aws_lambda_function.tag_compliance.function_name
  }
}
