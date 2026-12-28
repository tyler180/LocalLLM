# ---------------------------------------------------------------------------
# Dead letter queue: messages that exhaust maxReceiveCount land here and are
# the manual recovery path (see README "Operational recovery").
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name}-dlq"
  message_retention_seconds = var.dlq_retention_seconds
  tags                      = var.tags
}

# ---------------------------------------------------------------------------
# Main queue with a redrive policy back to itself -> DLQ.
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "main" {
  name                       = "${var.name}-events"
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  message_retention_seconds  = var.queue_retention_seconds
  receive_wait_time_seconds  = 20 # long polling: fewer empty receives, lower cost
  tags                       = var.tags

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.queue_max_receive_count
  })

  lifecycle {
    precondition {
      condition     = var.queue_visibility_timeout_seconds >= 6 * var.lambda_timeout_seconds
      error_message = "queue_visibility_timeout_seconds must be at least 6x lambda_timeout_seconds so an in-flight Lambda cannot have its message redelivered."
    }
  }
}

# EventBridge may only deliver to this queue, and only from this rule.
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
      values   = [aws_cloudwatch_event_rule.this.arn]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_policy.json
}

# ---------------------------------------------------------------------------
# EventBridge rule: filtered at the bus level so unrelated CloudTrail events
# never reach the queue (cost + poison-pill protection).
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "this" {
  name        = var.name
  description = "Route CloudTrail resource-creation events to the tag compliance pipeline"

  event_pattern = jsonencode({
    source      = var.event_sources
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = var.event_sources
      eventName   = var.event_names
    }
  })

  tags = var.tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule = aws_cloudwatch_event_rule.this.name
  arn  = aws_sqs_queue.main.arn
}

# ---------------------------------------------------------------------------
# Lambda execution role: least privilege.
#   - CloudWatch Logs for the function's own log group
#   - SQS consume only on the pipeline queue
#   - EC2/RDS read + tag (CreateTags/AddTagsToResource cannot be ARN-scoped
#     because resources are created dynamically between plan and apply)
#   - sts:AssumeRole only for the explicitly configured cross-account roles
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    effect = "Allow"

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }

    actions = ["sts:AssumeRole"]
  }
}

resource "aws_iam_role" "lambda" {
  name               = "${var.name}-lambda"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda" {
  statement {
    sid    = "CloudWatchLogs"
    effect = "Allow"
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  statement {
    sid    = "ConsumePipelineQueue"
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
    sid       = "EC2DiscoverAndTag"
    effect    = "Allow"
    actions   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
    resources = ["*"]
  }

  statement {
    sid       = "RDSDiscoverAndTag"
    effect    = "Allow"
    actions   = ["rds:DescribeDBInstances", "rds:AddTagsToResource"]
    resources = ["*"]
  }

  dynamic "statement" {
    for_each = length(var.account_roles) > 0 ? [1] : []
    content {
      sid       = "AssumeCrossAccountTaggingRoles"
      effect    = "Allow"
      actions   = ["sts:AssumeRole"]
      resources = values(var.account_roles)
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${var.name}-lambda"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

# ---------------------------------------------------------------------------
# Lambda function + log group
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${coalesce(var.lambda_function_name, var.name)}"
  retention_in_days = var.lambda_log_retention_days
  tags              = var.tags
}

locals {
  function_name = coalesce(var.lambda_function_name, "${var.name}-tagger")

  lambda_environment = {
    TAG_DRY_RUN               = var.dry_run ? "true" : "false"
    TAG_MANAGEDBY             = var.managed_by
    TAG_ACCOUNT_ENVIRONMENTS  = jsonencode(var.account_environments)
    TAG_ACCOUNT_ROLES         = jsonencode(var.account_roles)
    TAG_ALLOWED_ROLE_PATTERNS = jsonencode(var.allowed_role_patterns)
    TAG_MAX_CONCURRENCY       = tostring(var.max_concurrency)
    TAG_DEDUP_TTL_SECONDS     = tostring(var.dedup_ttl_seconds)
    TAG_DEDUP_MAX_ENTRIES     = tostring(var.dedup_max_entries)
  }
}

resource "aws_lambda_function" "this" {
  function_name = local.function_name
  role          = aws_iam_role.lambda.arn
  architectures = [var.lambda_architecture]
  timeout       = var.lambda_timeout_seconds
  memory_size   = var.lambda_memory_mb
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  publish       = false
  description   = "Multi-account tag compliance pipeline consumer"

  # Bounds total pipeline concurrency: the event source mapping cannot scale
  # beyond this many simultaneous invocations.
  reserved_concurrent_executions = var.esm_maximum_concurrency

  filename         = var.lambda_filename
  source_code_hash = var.lambda_filename != null ? filebase64sha256(var.lambda_filename) : null
  s3_bucket        = var.lambda_s3_bucket
  s3_key           = var.lambda_s3_key

  environment {
    variables = local.lambda_environment
  }

  tags = var.tags

  lifecycle {
    precondition {
      condition     = (var.lambda_filename == null) != (var.lambda_s3_bucket == null)
      error_message = "Exactly one of lambda_filename or lambda_s3_bucket must be set."
    }
    precondition {
      condition     = var.lambda_s3_bucket == null || var.lambda_s3_key != null
      error_message = "lambda_s3_key is required when lambda_s3_bucket is set."
    }
  }
}

# ---------------------------------------------------------------------------
# Event source mapping: partial batch item failures so SQS retries only the
# messages that genuinely failed (throttling, 5xx), not the whole batch.
# ---------------------------------------------------------------------------

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn        = aws_sqs_queue.main.arn
  function_name           = aws_lambda_function.this.arn
  batch_size              = var.esm_batch_size
  function_response_types = ["ReportBatchItemFailures"]
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${var.name}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages reached the dead letter queue; inspect and redrive (see README)."
  treat_missing_data  = var.alarm_ok_to_missing_data ? "notBreaching" : "breaching"
  alarm_actions       = var.alarm_sns_topic_arn == null ? [] : [var.alarm_sns_topic_arn]
  ok_actions          = var.alarm_sns_topic_arn == null ? [] : [var.alarm_sns_topic_arn]

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }

  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${var.name}-queue-old-messages"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 3
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest message is older than 15 minutes; the pipeline is falling behind or stuck."
  treat_missing_data  = var.alarm_ok_to_missing_data ? "notBreaching" : "breaching"
  alarm_actions       = var.alarm_sns_topic_arn == null ? [] : [var.alarm_sns_topic_arn]

  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }

  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 5
  alarm_description   = "Lambda invocation errors; check CloudWatch Logs for stack traces."
  treat_missing_data  = var.alarm_ok_to_missing_data ? "notBreaching" : "breaching"
  alarm_actions       = var.alarm_sns_topic_arn == null ? [] : [var.alarm_sns_topic_arn]

  dimensions = {
    FunctionName = aws_lambda_function.this.function_name
  }

  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "lambda_throttles" {
  alarm_name          = "${var.name}-lambda-throttles"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Throttles"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda invocations are being throttled (concurrency or account limits); messages will retry via SQS."
  treat_missing_data  = var.alarm_ok_to_missing_data ? "notBreaching" : "breaching"
  alarm_actions       = var.alarm_sns_topic_arn == null ? [] : [var.alarm_sns_topic_arn]

  dimensions = {
    FunctionName = aws_lambda_function.this.function_name
  }

  tags = var.tags
}