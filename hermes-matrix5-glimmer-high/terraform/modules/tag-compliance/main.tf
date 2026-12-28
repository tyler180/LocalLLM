locals {
  # JSON for the Lambda environment, built from the maps so operators
  # edit Terraform variables, not raw JSON strings.
  account_environments_json = jsonencode(var.account_environments)
  role_by_account_json      = jsonencode(var.role_by_account)
  allowed_regions_csv       = join(",", var.allowed_regions)
  zip_exists                = fileexists(var.lambda_zip_path)
}

# ---------------------------------------------------------------------------
# DLQ and main queue
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = var.dlq_message_retention_seconds
}

resource "aws_sqs_queue" "main" {
  name                       = var.name_prefix
  visibility_timeout_seconds = var.sqs_visibility_timeout_seconds
  message_retention_seconds  = var.sqs_message_retention_seconds

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.sqs_max_receive_count
  })
}

# Only EventBridge may send to the queue, and only from the event rule
# below. The Lambda deletes messages via its own role policy, not via a
# queue policy grant.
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
          ArnEquals = {
            "aws:SourceArn" = aws_cloudwatch_event_rule.tag_events.arn
          }
        }
      }
    ]
  })
}

# ---------------------------------------------------------------------------
# EventBridge: CloudTrail API events -> SQS (filtered)
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "tag_events" {
  name        = "${var.name_prefix}-cloudtrail-api"
  description = "CloudTrail RunInstances, CreateVolume and CreateDBInstance events for tag compliance."

  event_pattern = jsonencode({
    "detail-type" = ["AWS API Call via CloudTrail"]
    source        = ["aws.ec2", "aws.rds"]
    detail = {
      eventSource = ["ec2.amazonaws.com", "rds.amazonaws.com"]
      eventName   = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule      = aws_cloudwatch_event_rule.tag_events.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
}

# ---------------------------------------------------------------------------
# Lambda
# ---------------------------------------------------------------------------

resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-lambda"

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Principal = {
          Service = "lambda.amazonaws.com"
        }
        Action = "sts:AssumeRole"
      }
    ]
  })
}

# SQS + logs only. Tagging in other accounts goes through assumed roles
# (see aws_iam_role_policy.lambda_assume below); tagging in the Lambda's
# own account is an opt-in separate policy.
resource "aws_iam_role_policy" "lambda_sqs_logs" {
  name = "${var.name_prefix}-lambda-sqs-logs"
  role = aws_iam_role.lambda.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = [
          "sqs:ReceiveMessage",
          "sqs:DeleteMessage",
          "sqs:GetQueueAttributes",
        ]
        Resource = aws_sqs_queue.main.arn
      },
      {
        Effect = "Allow"
        Action = [
          "logs:CreateLogGroup",
          "logs:CreateLogStream",
          "logs:PutLogEvents",
        ]
        Resource = "${aws_cloudwatch_log_group.lambda.arn}:*"
      },
    ]
  })
}

resource "aws_iam_role_policy" "lambda_assume" {
  count = length(var.role_by_account) > 0 ? 1 : 0
  name  = "${var.name_prefix}-lambda-assume"
  role  = aws_iam_role.lambda.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = values(var.role_by_account)
      }
    ]
  })
}

resource "aws_iam_role_policy" "lambda_same_account_tagging" {
  count = var.allow_same_account_tagging ? 1 : 0
  name  = "${var.name_prefix}-lambda-same-account-tagging"
  role  = aws_iam_role.lambda.id

  # EC2/RDS tagging APIs cannot be scoped to specific resources, so the
  # statement uses Resource "*". The handler only ever tags resources
  # named by a filtered CloudTrail event; see README limitations.
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = [
          "ec2:CreateTags",
          "ec2:DescribeInstances",
          "ec2:DescribeVolumes",
          "rds:AddTagsToResource",
          "rds:DescribeDBInstances",
          "rds:ListTagsForResource",
        ]
        Resource = "*"
      }
    ]
  })
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name_prefix}"
  retention_in_days = var.log_retention_days
}

resource "aws_lambda_function" "tag_compliance" {
  function_name = var.name_prefix
  role          = aws_iam_role.lambda.arn
  handler       = var.lambda_handler
  runtime       = var.lambda_runtime
  package_type  = "Zip"
  filename      = var.lambda_zip_path
  timeout       = var.lambda_timeout_seconds
  memory_size   = var.lambda_memory_mb

  # Omitted (null) when the zip has not been built yet, so
  # `terraform validate` succeeds before `scripts/build.sh` runs.
  source_code_hash = local.zip_exists ? filebase64sha256(var.lambda_zip_path) : null

  environment {
    variables = {
      DRY_RUN              = var.dry_run ? "true" : "false"
      MANAGED_BY           = var.managed_by
      EXECUTION_ACCOUNT_ID = var.execution_account_id
      ACCOUNT_ENVIRONMENTS = local.account_environments_json
      ROLE_BY_ACCOUNT      = local.role_by_account_json
      ALLOWED_REGIONS      = local.allowed_regions_csv
      MAX_CONCURRENCY      = "5"
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn = aws_sqs_queue.main.arn
  function_name    = aws_lambda_function.tag_compliance.arn
  enabled          = true

  batch_size                         = var.event_source_batch_size
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]

  scaling_config {
    maximum_concurrency = var.event_source_max_concurrency
  }
}

# ---------------------------------------------------------------------------
# Target-account assumable role (deploy once per target account)
# ---------------------------------------------------------------------------

resource "aws_iam_role" "target" {
  count = var.create_target_role ? 1 : 0
  name  = var.target_role_name

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Principal = {
          AWS = "arn:aws:iam::${var.execution_account_id}:root"
        }
        Action = "sts:AssumeRole"
      }
    ]
  })
}

resource "aws_iam_role_policy" "target_tagging" {
  count = var.create_target_role ? 1 : 0
  name  = "${var.target_role_name}-tagging"
  role  = aws_iam_role.target[0].id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = [
          "ec2:CreateTags",
          "ec2:DescribeInstances",
          "ec2:DescribeVolumes",
          "rds:AddTagsToResource",
          "rds:DescribeDBInstances",
          "rds:ListTagsForResource",
        ]
        Resource = "*"
      }
    ]
  })
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_metric_alarm" "dlq_depth" {
  alarm_name          = "${var.name_prefix}-dlq-depth"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Average"
  threshold           = 0
  alarm_description   = "Messages in the tag-compliance DLQ: investigate before they expire."
  alarm_actions       = var.alarm_action_arns
  ok_actions          = var.alarm_action_arns

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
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
  alarm_description   = "Tag-compliance Lambda invocation errors."
  alarm_actions       = var.alarm_action_arns
  ok_actions          = var.alarm_action_arns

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
  alarm_description   = "Tag-compliance Lambda throttles."
  alarm_actions       = var.alarm_action_arns
  ok_actions          = var.alarm_action_arns

  dimensions = {
    FunctionName = aws_lambda_function.tag_compliance.function_name
  }
}

resource "aws_cloudwatch_metric_alarm" "sqs_age" {
  alarm_name          = "${var.name_prefix}-sqs-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest message in the tag-compliance queue is over 15 minutes old."
  alarm_actions       = var.alarm_action_arns
  ok_actions          = var.alarm_action_arns

  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
}
