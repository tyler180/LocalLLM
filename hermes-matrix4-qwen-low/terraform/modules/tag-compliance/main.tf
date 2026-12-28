terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

locals {
  name = "${var.project}-tag-compliance"

  lambda_env = {
    TAG_DRY_RUN            = var.dry_run ? "true" : "false"
    TAG_MAX_CONCURRENCY    = tostring(min(var.max_concurrency, 5))
    TAG_ACCOUNT_ENV_MAP    = jsonencode(var.account_env_map)
    TAG_ALLOWED_ROLE_ARNS  = join(",", var.allowed_role_arns)
    TAG_REQUIRED_TAGS      = join(",", var.required_tags)
    TAG_MANAGED_BY_DEFAULT = var.managed_by_default
    TAG_ASSUME_ROLE_NAME   = var.assume_role_name
    TAG_BATCH_SIZE         = tostring(var.batch_size)
    AWS_REGION             = var.lambda_region
  }

  create_sns = var.alarm_sns_topic_arn == "" && var.alarm_email != ""
}

# ---------------------------------------------------------------------------
# SQS: main queue + DLQ with redrive
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = var.queue_retention_seconds
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-queue"
  visibility_timeout_seconds = var.queue_visibility_timeout
  message_retention_seconds  = var.queue_retention_seconds
  tags                       = var.tags
}

resource "aws_sqs_queue_redrive_policy" "main" {
  queue_url = aws_sqs_queue.main.url

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.queue_max_receive_count
  })
}

# Allow EventBridge (CloudTrail notifications) to deliver into the queue.
data "aws_iam_policy_document" "queue_ingest" {
  statement {
    sid     = "AllowEventBridgeSend"
    effect  = "Allow"
    actions = ["sqs:SendMessage"]

    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }

    resources = [aws_sqs_queue.main.arn]

    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.cloudtrail.arn]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.url
  policy    = data.aws_iam_policy_document.queue_ingest.json
}

# ---------------------------------------------------------------------------
# EventBridge rule: filter CloudTrail to the three create events we enforce
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "cloudtrail" {
  name           = "${local.name}-rule"
  description    = "CloudTrail create events for tag enforcement"
  event_bus_name = "default"

  event_pattern = jsonencode({
    source      = ["aws.ec2", "aws.rds"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })

  tags = var.tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule           = aws_cloudwatch_event_rule.cloudtrail.name
  event_bus_name = "default"
  target_id      = "tag-compliance-sqs"
  arn            = aws_sqs_queue.main.arn
}

# ---------------------------------------------------------------------------
# Lambda
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "enforcer" {
  function_name = local.name
  role          = aws_iam_role.lambda.arn
  description   = "Enforces required tags on newly created EC2/EBS/RDS resources"
  timeout       = var.lambda_timeout
  memory_size   = var.lambda_memory_size

  dynamic "environment" {
    for_each = length(local.lambda_env) > 0 ? [1] : []
    content {
      variables = local.lambda_env
    }
  }

  image_uri = var.lambda_package_type == "Image" ? var.lambda_image_uri : null

  s3_bucket = var.lambda_package_type == "Zip" && var.lambda_zip_path == "" ? var.lambda_zip_s3_bucket : null
  s3_key    = var.lambda_package_type == "Zip" && var.lambda_zip_path == "" ? var.lambda_zip_s3_key : null

  filename         = var.lambda_package_type == "Zip" && var.lambda_zip_path != "" ? var.lambda_zip_path : null
  source_code_hash = var.lambda_package_type == "Zip" && var.lambda_zip_path != "" ? filebase64sha256(var.lambda_zip_path) : (var.lambda_package_type == "Zip" ? var.lambda_zip_s3_key : null)

  architectures = var.lambda_package_type == "Image" ? [var.lambda_architecture] : ["x86_64"]
  package_type  = var.lambda_package_type

  # Partial batch failure reporting: only failed messages are retried.
  # (Configured on the event source mapping below.)

  depends_on = [aws_cloudwatch_log_group.lambda]

  tags = var.tags

  lifecycle {
    ignore_changes = [environment]
  }
}

# Event source mapping: SQS -> Lambda, with ReportBatchItemFailures so the
# handler's BatchItemFailures response drives per-message retries and DLQ
# redrive.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.enforcer.arn
  batch_size                         = var.batch_size
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_batching_window_in_seconds = 5
}

# SQS ESMs have no maximum_concurrency attribute; bound parallelism with
# reserved concurrency on the function instead (hard ceiling: 5 batches).
resource "aws_lambda_concurrency" "enforcer" {
  function_name                  = aws_lambda_function.enforcer.function_name
  reserved_concurrent_executions = 5
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_sns_topic" "alerts" {
  count = local.create_sns ? 1 : 0
  name  = "${local.name}-alerts"
  tags  = var.tags
}

resource "aws_sns_topic_subscription" "email" {
  count     = local.create_sns ? 1 : 0
  topic_arn = aws_sns_topic.alerts[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

locals {
  alarm_topic = var.alarm_sns_topic_arn != "" ? var.alarm_sns_topic_arn : (local.create_sns ? aws_sns_topic.alerts[0].arn : null)
}

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${local.name}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Messages reached the DLQ: manual review required"
  alarm_actions       = local.alarm_topic == null ? [] : [local.alarm_topic]
  ok_actions          = local.alarm_topic == null ? [] : [local.alarm_topic]

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }

  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${local.name}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda invocation errors"
  alarm_actions       = local.alarm_topic == null ? [] : [local.alarm_topic]

  dimensions = {
    FunctionName = aws_lambda_function.enforcer.function_name
  }

  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${local.name}-queue-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest message older than 15 minutes: pipeline may be stalled"
  alarm_actions       = local.alarm_topic == null ? [] : [local.alarm_topic]

  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }

  tags = var.tags
}