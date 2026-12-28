variable "sns_topic_arn" {
  description = "Optional SNS topic arn for alarm notifications."
  type        = string
  default     = null
}

# ---------------------------------------------------------------------------
# DLQ + main queue with redrive
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = 1209600 # 14 days for operational recovery
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name_prefix}-events"
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  message_retention_seconds  = 345600 # 4 days
  tags                       = var.tags

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.dlq_max_receive_count
  })
}

# EventBridge may deliver to the queue.
data "aws_iam_policy_document" "queue_policy" {
  statement {
    sid       = "AllowEventBridgeSend"
    effect    = "Allow"
    actions   = ["sqs:SendMessage"]
    resources = [aws_sqs_queue.main.arn]

    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }

    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.main.arn]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_policy.json
}

# ---------------------------------------------------------------------------
# EventBridge rule: only the configured CloudTrail create events
# ---------------------------------------------------------------------------

locals {
  event_sources = distinct([for p in var.event_patterns : p.source])
  event_names   = distinct([for p in var.event_patterns : p.event_name])

  event_pattern = jsonencode({
    source        = local.event_sources
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = local.event_names
    }
  })
}

resource "aws_cloudwatch_event_rule" "main" {
  name          = "${var.name_prefix}-rule"
  description   = "Route CloudTrail resource-create events to the tag compliance pipeline"
  event_pattern = local.event_pattern
  tags          = var.tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule = aws_cloudwatch_event_rule.main.name
  arn  = aws_sqs_queue.main.arn
}

# ---------------------------------------------------------------------------
# Lambda
# ---------------------------------------------------------------------------

data "archive_file" "lambda" {
  type        = "zip"
  source_file = var.lambda_zip_path
  output_path = "${path.module}/.build/${var.name_prefix}-lambda.zip"
}

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "lambda" {
  name               = "${var.name_prefix}-lambda"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda" {
  # Consume the work queue only (no SendMessage: partial batch failures are
  # reported through the Lambda response, not by re-sending).
  statement {
    sid       = "ConsumeQueue"
    actions   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:ChangeMessageVisibility"]
    resources = [aws_sqs_queue.main.arn]
  }

  # Assume only the allowlisted cross-account roles.
  statement {
    sid     = "AssumeAllowlistedRoles"
    actions = ["sts:AssumeRole"]
    resources = [
      for acct, role in var.role_allowlist :
      "arn:aws:iam::${acct}:role/${role.role_name}"
    ]
  }

  # Tag EC2 instances and EBS volumes.
  statement {
    sid       = "Ec2Tag"
    actions   = ["ec2:CreateTags", "ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:DescribeTags"]
    resources = ["*"] # EC2 tagging cannot be resource-scoped pre-create
  }

  # Tag RDS instances.
  statement {
    sid       = "RdsTag"
    actions   = ["rds:AddTagsToResource", "rds:ListTagsForResource", "rds:DescribeDBInstances"]
    resources = ["*"]
  }

  statement {
    sid       = "Logs"
    actions   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["arn:aws:logs:*:*:log-group:/aws/lambda/${var.name_prefix}-lambda*"]
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${var.name_prefix}-lambda"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name_prefix}-lambda"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "main" {
  function_name    = "${var.name_prefix}-lambda"
  role             = aws_iam_role.lambda.arn
  filename         = data.archive_file.lambda.output_path
  source_code_hash = data.archive_file.lambda.output_base64sha256
  handler          = "bootstrap" # Go binary built with GOOS=linux
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  memory_size      = var.lambda_memory_mb
  timeout          = var.lambda_timeout_seconds
  tags             = var.tags

  # Bound total concurrency (hard cap 5).
  reserved_concurrent_executions = min(var.maximum_concurrency, 5)

  environment {
    variables = {
      TAGPIPE_DRY_RUN         = var.dry_run ? "true" : "false"
      TAGPIPE_ACCOUNT_ENV     = jsonencode(var.account_env)
      TAGPIPE_ROLE_ALLOWLIST  = jsonencode(var.role_allowlist)
      TAGPIPE_REQUIRED_TAGS   = join(",", var.required_tags)
      TAGPIPE_MANAGEDBY       = var.managedby_default
      TAGPIPE_MAX_CONCURRENCY = min(var.maximum_concurrency, 5)
      TAGPIPE_LOG_LEVEL       = "info"
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]
}

# Event source mapping with partial batch failure reporting.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.main.arn
  batch_size                         = var.batch_size
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_batching_window_in_seconds = 0 # process immediately; no aggregation
}

# Concurrency bound: reserved concurrency on the function (set above) caps
# in-flight Lambda instances at min(maximum_concurrency, 5), which bounds
# downstream AWS API volume. The old aws_lambda_concurrency resource and the
# ESM maximum_concurrency argument are not supported by current providers.

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${var.name_prefix}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages redriven to the DLQ: manual review required"
  alarm_actions       = var.sns_topic_arn != null ? [var.sns_topic_arn] : []
  ok_actions          = var.sns_topic_arn != null ? [var.sns_topic_arn] : []

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${var.name_prefix}-queue-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 3
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest message older than 15 minutes: pipeline is not keeping up"
  alarm_actions       = var.sns_topic_arn != null ? [var.sns_topic_arn] : []

  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name_prefix}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 5
  alarm_description   = "Lambda invocation errors in the last 5 minutes"
  alarm_actions       = var.sns_topic_arn != null ? [var.sns_topic_arn] : []

  dimensions = {
    FunctionName = aws_lambda_function.main.function_name
  }
  tags = var.tags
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
  alarm_description   = "Lambda throttled: concurrency or account limits hit"
  alarm_actions       = var.sns_topic_arn != null ? [var.sns_topic_arn] : []

  dimensions = {
    FunctionName = aws_lambda_function.main.function_name
  }
  tags = var.tags
}