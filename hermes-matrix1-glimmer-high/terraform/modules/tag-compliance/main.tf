data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

locals {
  # The Lambda always assumes an allowlisted role in the source account,
  # including its own, so the execution role never needs EC2/RDS tagging
  # permissions of its own. AssumeRole is restricted to exactly the
  # configured role ARNs.
  trusted_role_arns = distinct(values(var.trusted_roles))
  alarm_actions     = var.alarm_topic_arn != "" ? [var.alarm_topic_arn] : []
  common_tags       = merge(var.tags, { Name = var.name_prefix, ManagedBy = var.managed_by })
}

# --- Queues ---------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = var.dlq_message_retention_seconds
  tags                      = local.common_tags
}

resource "aws_sqs_queue" "main" {
  name                       = var.name_prefix
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = var.message_retention_seconds
  receive_wait_time_seconds  = 10

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })

  tags = local.common_tags
}

# EventBridge (the only producer) may send to the main queue, and only
# when the source ARN is the tagging rule below. The Lambda deletes
# messages via its IAM role, not via this policy.
resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "AllowEventBridgeRuleToSend"
        Effect    = "Allow"
        Principal = { Service = "events.amazonaws.com" }
        Action    = "sqs:SendMessage"
        Resource  = aws_sqs_queue.main.arn
        Condition = {
          ArnEquals = {
            "aws:SourceArn" = aws_cloudwatch_event_rule.tagging.arn
          }
        }
      }
    ]
  })
}

# --- EventBridge filtering -----------------------------------------------

# Only CloudTrail API events for the three supported create calls reach
# SQS. Everything else is filtered out before it can invoke the Lambda.
resource "aws_cloudwatch_event_rule" "tagging" {
  name           = "${var.name_prefix}-cloudtrail"
  description    = "CloudTrail API events for RunInstances, CreateVolume and CreateDBInstance."
  event_bus_name = var.event_bus_name

  event_pattern = jsonencode({
    source        = ["aws.ec2", "aws.rds"]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = ["ec2.amazonaws.com", "rds.amazonaws.com"]
      eventName   = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
}

resource "aws_cloudwatch_event_target" "to_sqs" {
  rule           = aws_cloudwatch_event_rule.tagging.name
  event_bus_name = var.event_bus_name
  target_id      = "sqs"
  arn            = aws_sqs_queue.main.arn
  role_arn       = aws_iam_role.eventbridge.arn
}

# Cross-account delivery: workload accounts publish into this bus via
# event-bus sharing. This policy grants PutEvents to the listed source
# accounts only. Without sharing, each workload account must have its own
# CloudTrail -> EventBridge rule and forward to the central SQS queue;
# the queue policy above then needs the per-account rule ARNs instead.
# See README "Limitations".
resource "aws_iam_role" "eventbridge" {
  name = "${var.name_prefix}-eventbridge-target"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "events.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
  tags = local.common_tags
}

resource "aws_iam_role_policy" "eventbridge_sqs" {
  name = "${var.name_prefix}-eventbridge-sqs"
  role = aws_iam_role.eventbridge.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "sqs:SendMessage"
      Resource = aws_sqs_queue.main.arn
    }]
  })
}

# --- Lambda ---------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name_prefix}"
  retention_in_days = var.log_retention_days
  tags              = local.common_tags
}

resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-lambda"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
  tags = local.common_tags
}

# Least privilege for the execution role: logs, read/delete on the one
# queue, and AssumeRole for exactly the allowlisted cross-account roles.
# No EC2/RDS permissions: tagging is done with assumed-role credentials.
resource "aws_iam_role_policy" "lambda" {
  name = "${var.name_prefix}-lambda"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "Logs"
        Effect = "Allow"
        Action = ["logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = [
          aws_cloudwatch_log_group.lambda.arn,
          "${aws_cloudwatch_log_group.lambda.arn}:*",
        ]
      },
      {
        Sid    = "SQS"
        Effect = "Allow"
        Action = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
        Resource = [
          aws_sqs_queue.main.arn,
        ]
      },
      {
        Sid      = "AssumeAllowlistedRoles"
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = local.trusted_role_arns
      },
    ]
  })
}

resource "aws_lambda_function" "tagging" {
  function_name = var.name_prefix
  filename      = var.lambda_zip_path
  handler       = "bootstrap"
  runtime       = var.lambda_runtime
  architectures = var.lambda_architectures
  role          = aws_iam_role.lambda.arn
  timeout       = var.lambda_timeout_seconds
  memory_size   = var.lambda_memory_size

  environment {
    variables = {
      DRY_RUN              = tostring(var.dry_run)
      MANAGED_BY           = var.managed_by
      ACCOUNT_ENVIRONMENTS = jsonencode(var.account_environments)
      TRUSTED_ROLES        = jsonencode(var.trusted_roles)
      MAX_CONCURRENCY      = "5"
      MAX_ATTEMPTS         = "4"
      BASE_BACKOFF_MS      = "100"
    }
  }

  tags = local.common_tags

  depends_on = [aws_cloudwatch_log_group.lambda]
}

# Partial failure reporting: only BatchItemFailures entries are returned
# to SQS for redelivery; all other records in the batch are deleted.
# scaling_config.maximum_concurrency bounds parallel SQS polling at 5,
# matching the in-Lambda processing bound (they are independent limits).
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagging.arn
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = var.maximum_batching_window_seconds
  function_response_types            = ["ReportBatchItemFailures"]
  enabled                            = true

  scaling_config {
    maximum_concurrency = 5
  }
}

# --- Alarms ---------------------------------------------------------------

resource "aws_cloudwatch_metric_alarm" "dlq_depth" {
  count               = var.enable_alarms ? 1 : 0
  alarm_name          = "${var.name_prefix}-dlq-depth"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages in the DLQ: tagging events that exhausted retries."
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  alarm_actions      = local.alarm_actions
  ok_actions         = local.alarm_actions
  treat_missing_data = "notBreaching"
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  count               = var.enable_alarms ? 1 : 0
  alarm_name          = "${var.name_prefix}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda invocation errors (whole-batch failures; partial failures surface via DLQ/redrive)."
  dimensions = {
    FunctionName = aws_lambda_function.tagging.function_name
  }
  alarm_actions      = local.alarm_actions
  ok_actions         = local.alarm_actions
  treat_missing_data = "notBreaching"
}

resource "aws_cloudwatch_metric_alarm" "sqs_age" {
  count               = var.enable_alarms ? 1 : 0
  alarm_name          = "${var.name_prefix}-sqs-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 300
  alarm_description   = "Oldest message in the main queue is aging: Lambda is falling behind or failing."
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
  alarm_actions      = local.alarm_actions
  ok_actions         = local.alarm_actions
  treat_missing_data = "notBreaching"
}
