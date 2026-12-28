terraform {
  required_version = ">= 1.5"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

locals {
  # Role ARNs derived from the cross_account_roles map (account -> role name).
  # The Lambda environment carries the allowlist the Go code enforces;
  # IAM AssumeRole permissions below are scoped to exactly those ARNs.
  cross_account_role_arns = {
    for account, role_name in var.cross_account_roles :
    account => "arn:aws:iam::${account}:role/${role_name}"
  }

  lambda_env = merge(var.lambda_environment, {
    TAG_COMPLIANCE_DRY_RUN              = tostring(var.dry_run)
    TAG_COMPLIANCE_MANAGED_BY           = var.managed_by
    TAG_COMPLIANCE_CENTRAL_ACCOUNT_ID   = var.central_account_id
    TAG_COMPLIANCE_ACCOUNT_ENVIRONMENTS = jsonencode(var.account_environment_map)
    TAG_COMPLIANCE_ALLOWED_ROLES        = jsonencode(local.cross_account_role_arns)
  })
}

# ---------------------------------------------------------------------------
# DLQ + main queue
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = 1209600 # 14 days, to allow manual redrive
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name_prefix}-events"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = 345600 # 4 days
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
  tags = var.tags
}

# Queue policy: only EventBridge (events.amazonaws.com) may send to the
# main queue, and only from this account's rules. Lambda receives via the
# event source mapping, which needs no explicit SendMessage grant.
data "aws_caller_identity" "current" {}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "AllowEventBridgeSend"
        Effect = "Allow"
        Principal = {
          Service = "events.amazonaws.com"
        }
        Action   = "sqs:SendMessage"
        Resource = aws_sqs_queue.main.arn
        Condition = {
          StringEquals = {
            "aws:SourceAccount" = data.aws_caller_identity.current.account_id
          }
        }
      },
      {
        Sid    = "AllowLambdaReceive"
        Effect = "Allow"
        Principal = {
          AWS = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:role/${aws_iam_role.lambda.name}"
        }
        Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
        Resource = aws_sqs_queue.main.arn
      }
    ]
  })
}

# ---------------------------------------------------------------------------
# EventBridge: CloudTrail API events -> SQS
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "api_calls" {
  name        = "${var.name_prefix}-cloudtrail-create"
  description = "CloudTrail create events for EC2 RunInstances, EBS CreateVolume and RDS CreateDBInstance."

  # detail-type "AWS API Call via CloudTrail" is the EventBridge
  # integration shape for CloudTrail. The eventName filter keeps unrelated
  # API calls out of the queue.
  event_pattern = jsonencode({
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = ["ec2.amazonaws.com", "rds.amazonaws.com"]
      eventName   = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
  tags = var.tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule      = aws_cloudwatch_event_rule.api_calls.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
  role_arn  = aws_iam_role.eventbridge_to_sqs.arn
}

# EventBridge needs permission to send to SQS on behalf of the rule.
resource "aws_iam_role" "eventbridge_to_sqs" {
  name = "${var.name_prefix}-eventbridge-to-sqs"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Principal = {
        Service = "events.amazonaws.com"
      }
      Action = "sts:AssumeRole"
    }]
  })
  tags = var.tags
}

resource "aws_iam_role_policy" "eventbridge_to_sqs" {
  name = "${var.name_prefix}-eventbridge-to-sqs"
  role = aws_iam_role.eventbridge_to_sqs.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "sqs:SendMessage"
      Resource = aws_sqs_queue.main.arn
    }]
  })
}

# ---------------------------------------------------------------------------
# Lambda
# ---------------------------------------------------------------------------

resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-lambda"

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

# Least privilege for the Lambda role itself: it may only receive/delete
# from its own queue, write its own logs, and assume the allowlisted
# cross-account roles. Tagging APIs are granted to the *assumed* roles
# (see terraform/modules/tag-compliance-role), not to the Lambda role.
resource "aws_iam_role_policy" "lambda" {
  name = "${var.name_prefix}-lambda"
  role = aws_iam_role.lambda.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat(
      [{
        Effect = "Allow"
        Action = [
          "logs:CreateLogStream",
          "logs:PutLogEvents",
        ]
        Resource = "${aws_cloudwatch_log_group.lambda.arn}:*"
        }, {
        Effect = "Allow"
        Action = [
          "sqs:ReceiveMessage",
          "sqs:DeleteMessage",
          "sqs:GetQueueAttributes",
        ]
        Resource = aws_sqs_queue.main.arn
      }],
      length(local.cross_account_role_arns) > 0 ? [{
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = values(local.cross_account_role_arns)
      }] : [],
    )
  })
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name_prefix}"
  retention_in_days = 30
  tags              = var.tags
}

resource "aws_lambda_function" "tagger" {
  function_name = "${var.name_prefix}-tagger"
  description   = "Applies required tags to resources created by EC2/EBS/RDS API calls."
  role          = aws_iam_role.lambda.arn
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = ["arm64"]
  filename      = var.lambda_zip_path
  timeout       = var.lambda_timeout_seconds
  memory_size   = 512

  environment {
    variables = local.lambda_env
  }

  depends_on = [aws_cloudwatch_log_group.lambda]
  tags       = var.tags
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn = aws_sqs_queue.main.arn
  function_name    = aws_lambda_function.tagger.arn
  enabled          = true

  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = var.maximum_batching_window_seconds
  # ReportBatchItemFailures: only failed records are retried by SQS;
  # successful records are deleted even when others in the batch fail.
  function_response_types = ["ReportBatchItemFailures"]

  scaling_config {
    # Match the handler's internal bound of 5 concurrent messages per
    # invocation; Lambda scales invocations separately.
    maximum_concurrency = 5
  }
}

# Cross-account tagging roles live in the separate
# terraform/modules/tag-compliance-role module and are deployed in each
# source account (separate state). This module only allowlists and
# assumes them; the Lambda role itself is never granted tagging APIs.

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_metric_alarm" "dlq_depth" {
  alarm_name          = "${var.name_prefix}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  ok_actions          = var.alarm_actions
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${var.name_prefix}-queue-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 300
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  ok_actions          = var.alarm_actions
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name_prefix}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  ok_actions          = var.alarm_actions
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
}

resource "aws_cloudwatch_metric_alarm" "lambda_throttles" {
  alarm_name          = "${var.name_prefix}-lambda-throttles"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Throttles"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  ok_actions          = var.alarm_actions
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
}

resource "aws_cloudwatch_metric_alarm" "iterator_age" {
  alarm_name          = "${var.name_prefix}-iterator-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "IteratorAge"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Maximum"
  threshold           = 300
  treat_missing_data  = "notBreaching"
  alarm_actions       = var.alarm_actions
  ok_actions          = var.alarm_actions
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
}
