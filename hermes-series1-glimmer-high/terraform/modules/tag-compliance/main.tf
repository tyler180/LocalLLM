data "aws_caller_identity" "current" {}

data "aws_region" "current" {}

locals {
  # Cross-account allowlist defaults to every mapped account.
  allowed_accounts = length(var.allowed_accounts) > 0 ? var.allowed_accounts : keys(var.account_env_mappings)

  # Role ARNs for accounts other than this one (the Lambda uses its own
  # credentials for local-account events).
  cross_account_role_arns = [
    for acct in local.allowed_accounts : replace(
      replace(var.cross_account_role_arn_template, "{account}", acct),
      "{role}", var.cross_account_role_name,
    )
    if acct != data.aws_caller_identity.current.account_id
  ]

  queue_name = "${var.name_prefix}-events"
  dlq_name   = "${var.name_prefix}-dlq"
}

# ---------------------------------------------------------------------------
# DLQ and main queue
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = local.dlq_name
  message_retention_seconds = var.message_retention_seconds

  tags = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = local.queue_name
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = var.message_retention_seconds

  # After max_receive_count failed deliveries, SQS moves the message to the
  # DLQ. With partial batch failure reporting, only failed messages are
  # retried, so this counts retries of the failing messages only.
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })

  tags = var.tags
}

# Only EventBridge (the event rule below) may send to the queue.
resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "AllowEventBridgeSendMessage"
        Effect    = "Allow"
        Principal = { Service = "events.amazonaws.com" }
        Action    = "sqs:SendMessage"
        Resource  = aws_sqs_queue.main.arn
        Condition = {
          ArnEquals = { "aws:SourceArn" = aws_cloudwatch_event_rule.api_calls.arn }
        }
      },
    ]
  })
}

# ---------------------------------------------------------------------------
# EventBridge: CloudTrail API events -> SQS
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "api_calls" {
  name           = "${var.name_prefix}-cloudtrail-api"
  event_bus_name = var.event_bus_name
  description    = "CloudTrail API events for EC2/RDS resource creation"

  event_pattern = jsonencode({
    source        = ["aws.ec2", "aws.rds"]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule           = aws_cloudwatch_event_rule.api_calls.name
  event_bus_name = var.event_bus_name
  target_id      = "SQS"
  arn            = aws_sqs_queue.main.arn
  # No input transformer: the full EventBridge event (including detail) is
  # delivered as the SQS message body.
}

# ---------------------------------------------------------------------------
# Lambda execution role: least privilege
# ---------------------------------------------------------------------------

resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-lambda"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect    = "Allow"
        Principal = { Service = "lambda.amazonaws.com" }
        Action    = "sts:AssumeRole"
      },
    ]
  })

  tags = var.tags
}

resource "aws_iam_role_policy" "lambda" {
  name = "${var.name_prefix}-lambda"
  role = aws_iam_role.lambda.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "ReceiveFromQueue"
        Effect = "Allow"
        Action = [
          "sqs:ReceiveMessage",
          "sqs:DeleteMessage",
          "sqs:GetQueueAttributes",
          "sqs:ChangeMessageVisibility",
        ]
        Resource = aws_sqs_queue.main.arn
      },
      {
        Sid    = "DescribeAndTagEC2"
        Effect = "Allow"
        Action = [
          "ec2:DescribeInstances",
          "ec2:DescribeVolumes",
          "ec2:CreateTags",
        ]
        Resource = "*"
      },
      {
        Sid    = "DescribeAndTagRDS"
        Effect = "Allow"
        Action = [
          "rds:DescribeDBInstances",
          "rds:AddTagsToResource",
        ]
        Resource = "*"
      },
      {
        Sid      = "AssumeCrossAccountRoles"
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = local.cross_account_role_arns
      },
      {
        Sid    = "WriteLogs"
        Effect = "Allow"
        Action = [
          "logs:CreateLogGroup",
          "logs:CreateLogStream",
          "logs:PutLogEvents",
        ]
        Resource = "arn:aws:logs:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/${var.name_prefix}-lambda:*"
      },
    ]
  })
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name_prefix}-lambda"
  retention_in_days = var.log_retention_days

  tags = var.tags
}

# ---------------------------------------------------------------------------
# Lambda function
# ---------------------------------------------------------------------------

resource "aws_lambda_function" "main" {
  function_name = "${var.name_prefix}-lambda"
  filename      = var.lambda_zip_path
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = var.lambda_architectures
  role          = aws_iam_role.lambda.arn
  timeout       = var.lambda_timeout
  memory_size   = var.lambda_memory_size

  source_code_hash = filebase64sha256(var.lambda_zip_path)

  environment {
    variables = {
      DRY_RUN                         = tostring(var.dry_run)
      MANAGED_BY                      = var.managed_by
      ACCOUNT_ENV_MAPPINGS            = jsonencode(var.account_env_mappings)
      ALLOWED_ACCOUNTS                = jsonencode(local.allowed_accounts)
      LOCAL_ACCOUNT_ID                = data.aws_caller_identity.current.account_id
      CROSS_ACCOUNT_ROLE_NAME         = var.cross_account_role_name
      CROSS_ACCOUNT_ROLE_ARN_TEMPLATE = var.cross_account_role_arn_template
      MAX_CONCURRENCY                 = tostring(var.max_concurrency)
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]

  tags = var.tags
}

# Event source mapping with partial failure reporting: only the
# BatchItemFailures returned by the function are retried by SQS; successful
# messages are deleted.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.main.arn
  enabled                            = true
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = var.maximum_batching_window_in_seconds
  function_response_types            = ["ReportBatchItemFailures"]

  scaling_config {
    maximum_concurrency = var.max_concurrency
  }
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_metric_alarm" "dlq_depth" {
  count = var.alarm_enabled ? 1 : 0

  alarm_name          = "${var.name_prefix}-dlq-depth"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Sum"
  threshold           = 0
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  count = var.alarm_enabled ? 1 : 0

  alarm_name          = "${var.name_prefix}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 60
  statistic           = "Sum"
  threshold           = 0
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions

  dimensions = {
    FunctionName = aws_lambda_function.main.function_name
  }
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  count = var.alarm_enabled ? 1 : 0

  alarm_name          = "${var.name_prefix}-queue-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 3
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
