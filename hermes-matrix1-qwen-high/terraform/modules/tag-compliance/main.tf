# Tag compliance pipeline: EventBridge -> SQS (+DLQ) -> Go Lambda (SDK v2).
# All resources are created in the provider's default region/account unless a
# provider alias is supplied.

data "aws_caller_identity" "current" {}
data "aws_region" "current" {}
data "aws_partition" "current" {}

locals {
  name           = var.name_prefix
  queue_url      = aws_sqs_queue.main.id
  arn_prefix     = "arn:${data.aws_partition.current.partition}"
  source_account = data.aws_caller_identity.current.account_id
}

# ---------------------------------------------------------------------------
# DLQ + main queue with redrive
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = 1209600 # 14 days for post-mortem analysis
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-queue"
  visibility_timeout_seconds = var.visibility_timeout
  message_retention_seconds  = 345600 # 4 days
  receive_wait_time_seconds  = 20     # long polling

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })

  tags = var.tags
}

# Allow EventBridge (in this account and, via bus policy, partner accounts)
# to send to the queue. Least privilege: SendMessage only, scoped by source.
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
      test     = "ArnLike"
      variable = "aws:SourceArn"
      values   = ["${local.arn_prefix}:events:${data.aws_region.current.region}:${local.source_account}:event-bus/default"]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_policy.json
}

# ---------------------------------------------------------------------------
# EventBridge rule: filter to the three CloudTrail actions we handle
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "trail_events" {
  name           = "${local.name}-rule"
  description    = "Route CloudTrail resource-creation events to the tag compliance pipeline"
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
  rule      = aws_cloudwatch_event_rule.trail_events.name
  target_id = "tag-compliance-sqs"
  arn       = aws_sqs_queue.main.arn
}

# ---------------------------------------------------------------------------
# Lambda: least-privilege execution role
# ---------------------------------------------------------------------------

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
  name               = "${local.name}-lambda-role"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

# Queue consumption: only this queue, only receive/delete/change-visibility.
data "aws_iam_policy_document" "lambda_queue" {
  statement {
    effect = "Allow"
    actions = [
      "sqs:ReceiveMessage",
      "sqs:DeleteMessage",
      "sqs:GetQueueAttributes",
      "sqs:ChangeMessageVisibility",
    ]
    resources = [aws_sqs_queue.main.arn]
  }
}

# Tag writes: CreateTags on EC2, AddTagsToResource on RDS, plus describes used
# for existence checks and conflict detection. Resource-level scoping is not
# possible for CreateTags across arbitrary accounts, so scope by action only.
data "aws_iam_policy_document" "lambda_tagging" {
  statement {
    sid    = "EC2Describe"
    effect = "Allow"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
    ]
    resources = ["*"]
  }
  statement {
    sid       = "EC2Tag"
    effect    = "Allow"
    actions   = ["ec2:CreateTags"]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/environment"
      values   = distinct(values(var.environment_account_map))
    }
  }
  statement {
    sid    = "RDSDescribeAndTag"
    effect = "Allow"
    actions = [
      "rds:DescribeDBInstances",
      "rds:AddTagsToResource",
    ]
    resources = ["*"]
  }
}

data "aws_iam_policy_document" "lambda_logs" {
  statement {
    effect = "Allow"
    actions = [
      "logs:CreateLogGroup",
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${local.arn_prefix}:logs:${data.aws_region.current.region}:${local.source_account}:*"]
  }
}

resource "aws_iam_role_policy" "lambda_queue" {
  name   = "${local.name}-queue-consume"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_queue.json
}

resource "aws_iam_role_policy" "lambda_tagging" {
  name   = "${local.name}-tagging"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_tagging.json
}

resource "aws_iam_role_policy" "lambda_logs" {
  name   = "${local.name}-logs"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_logs.json
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

data "archive_file" "lambda" {
  type        = "zip"
  source_file = var.lambda_zip_path
  output_path = "${path.module}/../.build/${local.name}-lambda.zip"
}

resource "aws_lambda_function" "pipeline" {
  function_name    = local.name
  role             = aws_iam_role.lambda.arn
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  timeout          = var.lambda_timeout
  memory_size      = var.lambda_memory
  filename         = data.archive_file.lambda.output_path
  source_code_hash = data.archive_file.lambda.output_base64sha256
  publish          = true
  # Bound total pipeline concurrency (independent of in-process worker pool).
  reserved_concurrent_executions = var.reserved_concurrency

  environment {
    variables = {
      TAG_DRY_RUN                 = var.dry_run ? "true" : "false"
      TAG_ENVIRONMENT_ACCOUNT_MAP = jsonencode(var.environment_account_map)
      TAG_ALLOWED_ROLE_ARNS       = join(",", var.allowed_role_arns)
      TAG_MANAGED_BY_DEFAULT      = var.managed_by_default
      TAG_SKIP_ASG_MANAGED        = var.skip_asg_managed ? "true" : "false"
      TAG_MAX_RECEIVE_COUNT       = tostring(var.max_receive_count)
      LOG_LEVEL                   = var.log_level
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]
  tags       = var.tags
}

resource "aws_lambda_alias" "live" {
  name             = "live"
  function_name    = aws_lambda_function.pipeline.function_name
  function_version = aws_lambda_function.pipeline.version
}

# ---------------------------------------------------------------------------
# Event source mapping: partial batch failure reporting, bounded concurrency
# ---------------------------------------------------------------------------

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_alias.live.arn
  batch_size                         = var.batch_size
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_batching_window_in_seconds = 0
  parallelization_factor             = 1 # one batch at a time per mapping; bound total via reserved concurrency
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_sns_topic" "alarms" {
  count = var.alarm_email != "" ? 1 : 0
  name  = "${local.name}-alarms"
  tags  = var.tags
}

resource "aws_sns_topic_subscription" "alarm_email" {
  count     = var.alarm_email != "" ? 1 : 0
  topic_arn = aws_sns_topic.alarms[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${local.name}-dlq-messages"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Messages reached the dead-letter queue; inspect for poison or persistent failures."
  alarm_actions       = var.alarm_email != "" ? [aws_sns_topic.alarms[0].arn] : []
  ok_actions          = var.alarm_email != "" ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${local.name}-queue-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 2
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest message waiting longer than 15 minutes; pipeline may be stalled or throttled."
  alarm_actions       = var.alarm_email != "" ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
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
  alarm_description   = "Lambda invocation errors; check structured logs for remediation failures."
  alarm_actions       = var.alarm_email != "" ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = {
    FunctionName = aws_lambda_function.pipeline.function_name
  }
}

resource "aws_cloudwatch_metric_alarm" "lambda_throttles" {
  alarm_name          = "${local.name}-lambda-throttles"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Throttles"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda throttled (reserved concurrency reached); messages will back up on the queue."
  alarm_actions       = var.alarm_email != "" ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = {
    FunctionName = aws_lambda_function.pipeline.function_name
  }
}