locals {
  # JSON environment variables for the Lambda. ACCOUNT_ENV_MAPPING is the
  # allowlist: the Lambda refuses to assume roles in unmapped accounts.
  lambda_environment = {
    DRY_RUN                      = tostring(var.dry_run)
    ACCOUNT_ENV_MAPPING          = jsonencode(var.account_env_mapping)
    ROLE_ARN_MAPPING             = jsonencode(var.role_arn_mapping)
    ROLE_NAME                    = var.role_name
    MANAGEDBY                    = var.managedby
    MAX_CONCURRENCY              = "5"
    MAX_ATTEMPTS                 = "4"
    RETRY_BASE_DELAY_MS          = "100"
    ASSUME_ROLE_DURATION_SECONDS = "3600"
  }

  # EventBridge in a source account targets the central SQS queue. The
  # queue policy is the only cross-account gate: it admits only the
  # events.amazonaws.com principal from the listed source event buses.
  source_arns = [for s in var.source_accounts : "arn:aws:events:${s.region}:${s.account_id}:event-bus/default"]
  source_ids  = [for s in var.source_accounts : s.account_id]

  # Role ARNs the Lambda execution role may assume: an explicit
  # role_arn_mapping entry when present, otherwise the derived
  # role/<role_name> for that account. Both code and Terraform use the
  # same fallback, so partial mappings still grant every mapped account.
  assumable_role_arns = distinct([
    for acct in keys(var.account_env_mapping) :
    lookup(var.role_arn_mapping, acct, "arn:aws:sts::${acct}:role/${var.role_name}")
  ])
}

# ---------------------------------------------------------------------------
# Queues: main queue with a DLQ and redrive policy.
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                       = "${var.name_prefix}-dlq"
  message_retention_seconds  = var.queue_message_retention_seconds
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds

  tags = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = var.name_prefix
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  message_retention_seconds  = var.queue_message_retention_seconds
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.queue_max_receive_count
  })

  tags = var.tags
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "AllowEventBridgeFromSourceAccounts"
        Effect = "Allow"
        Principal = {
          Service = "events.amazonaws.com"
        }
        Action   = "sqs:SendMessage"
        Resource = aws_sqs_queue.main.arn
        Condition = {
          ArnEquals = {
            "aws:SourceArn" = local.source_arns
          }
          StringEquals = {
            "aws:SourceAccount" = local.source_ids
          }
        }
      },
      {
        Sid    = "AllowLambdaToManageQueue"
        Effect = "Allow"
        Principal = {
          AWS = aws_iam_role.lambda.arn
        }
        Action = [
          "sqs:ReceiveMessage",
          "sqs:DeleteMessage",
          "sqs:GetQueueAttributes",
          "sqs:ChangeMessageVisibility",
        ]
        Resource = aws_sqs_queue.main.arn
      },
    ]
  })
}

# ---------------------------------------------------------------------------
# Lambda
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name_prefix}"
  retention_in_days = var.log_retention_days

  tags = var.tags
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

  tags = var.tags
}

resource "aws_iam_role_policy" "lambda" {
  name = "${var.name_prefix}-lambda"
  role = aws_iam_role.lambda.id

  # Least privilege: the central Lambda only reads/deletes from its own
  # queue, writes its own logs, and assumes the allowlisted source
  # roles. Tag writes happen under the assumed source-account role, not
  # under this role.
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "SQS"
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
        Sid      = "AssumeSourceRoles"
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = local.assumable_role_arns
      },
      {
        Sid    = "Logs"
        Effect = "Allow"
        Action = [
          "logs:CreateLogStream",
          "logs:PutLogEvents",
        ]
        Resource = "${aws_cloudwatch_log_group.lambda.arn}:*"
      },
    ]
  })
}

resource "aws_lambda_function" "tag_compliance" {
  function_name = var.name_prefix
  role          = aws_iam_role.lambda.arn
  handler       = "bootstrap"
  runtime       = "go1.x"
  architectures = [var.lambda_architecture]
  timeout       = var.lambda_timeout_seconds
  memory_size   = var.lambda_memory_mb
  filename      = var.lambda_zip_path
  # filebase64sha256 is evaluated at plan time; build the artifact first
  # (scripts/build.sh) before running terraform plan/apply.
  source_code_hash = filebase64sha256(var.lambda_zip_path)

  environment {
    variables = local.lambda_environment
  }

  depends_on = [aws_cloudwatch_log_group.lambda]

  tags = var.tags
}

resource "aws_lambda_event_source_mapping" "queue" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tag_compliance.arn
  batch_size                         = var.event_source_batch_size
  maximum_batching_window_in_seconds = var.event_source_maximum_batching_window_seconds
  function_response_types            = ["ReportBatchItemFailures"]

  scaling_config {
    maximum_concurrency = var.event_source_maximum_concurrency
  }
}

# ---------------------------------------------------------------------------
# Alarms: DLQ depth, oldest-message age, Lambda errors and throttles.
# ---------------------------------------------------------------------------

locals {
  alarm_actions = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}

resource "aws_cloudwatch_metric_alarm" "dlq_messages" {
  alarm_name          = "${var.name_prefix}-dlq-messages-visible"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 0
  alarm_actions       = local.alarm_actions
  treat_missing_data  = "notBreaching"

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${var.name_prefix}-queue-oldest-message-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 600
  alarm_actions       = local.alarm_actions
  treat_missing_data  = "notBreaching"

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
  alarm_actions       = local.alarm_actions
  treat_missing_data  = "notBreaching"

  dimensions = {
    FunctionName = aws_lambda_function.tag_compliance.function_name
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
  alarm_actions       = local.alarm_actions
  treat_missing_data  = "notBreaching"

  dimensions = {
    FunctionName = aws_lambda_function.tag_compliance.function_name
  }
}
