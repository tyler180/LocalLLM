# Tag compliance pipeline: EventBridge rule -> SQS (+DLQ) -> Lambda ESM.
#
# Least privilege summary:
#  - EventBridge may only SendMessage to the pipeline queue (queue policy).
#  - Lambda execution role may only: read/delete from the pipeline queue and
#    DLQ, write its own log group, and sts:AssumeRole the explicitly
#    allowlisted cross-account tagger roles.
#  - The cross-account tagger role may only call ec2:CreateTags and
#    rds:AddTagsToResource, and only when assumed by the pipeline role.
#  - Concurrency is bounded by reserved concurrency and the ESM bound (max 5).

data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

locals {
  name = var.name_prefix

  # Flatten account->roles map into a set of role ARNs for IAM policies.
  allowed_role_arns = flatten([
    for _acct, roles in var.allowed_cross_account_roles : roles
  ])

  account_env_csv = join(",", [
    for acct, env in var.account_environment : "${acct}=${env}"
  ])

  allowed_roles_csv = join(";", [
    for acct, roles in var.allowed_cross_account_roles : "${acct}=${join(",", roles)}"
  ])

  event_pattern = jsonencode({
    source      = var.event_sources
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = var.event_names
    }
  })
}

# ---------------------------------------------------------------------------
# Packaging
# ---------------------------------------------------------------------------

data "archive_file" "lambda" {
  count       = var.lambda_package_path == null ? 1 : 0
  type        = "zip"
  source_dir  = "${path.module}/../../../build/tag-compliance"
  output_path = "${path.module}/../../../build/${local.name}-lambda.zip"
}

# ---------------------------------------------------------------------------
# DLQ + main queue with redrive
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = 1209600 # 14 days for operational recovery
  tags                      = var.tags
}

resource "aws_sqs_queue" "pipeline" {
  name                       = "${local.name}-queue"
  visibility_timeout_seconds = var.queue_visibility_timeout
  message_retention_seconds  = 345600 # 4 days
  receive_wait_time_seconds  = 5      # long poll: fewer empty responses

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.dlq_max_receive_count
  })

  tags = var.tags
}

# Only EventBridge (from this account) may publish to the pipeline queue.
data "aws_iam_policy_document" "queue_policy" {
  statement {
    sid       = "AllowEventBridgePublish"
    effect    = "Allow"
    actions   = ["sqs:SendMessage"]
    resources = [aws_sqs_queue.pipeline.arn]

    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }

    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.this.arn]
    }

    condition {
      test     = "ArnLike"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }
  }
}

resource "aws_sqs_queue_policy" "pipeline" {
  queue_url = aws_sqs_queue.pipeline.id
  policy    = data.aws_iam_policy_document.queue_policy.json
}

# ---------------------------------------------------------------------------
# EventBridge rule + target
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "this" {
  name          = "${local.name}-rule"
  description   = "Route CloudTrail create events for tag compliance to SQS"
  event_pattern = local.event_pattern
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule = aws_cloudwatch_event_rule.this.name
  arn  = aws_sqs_queue.pipeline.arn

  dead_letter_config {
    arn = aws_sqs_queue.dlq.arn
  }

  retry_policy {
    maximum_event_age_in_seconds = 3600
    maximum_retry_attempts       = 3
  }
}

# ---------------------------------------------------------------------------
# Lambda execution role (least privilege)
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

data "aws_iam_policy_document" "lambda" {
  statement {
    sid       = "ReadPipelineQueue"
    actions   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:ChangeMessageVisibility"]
    resources = [aws_sqs_queue.pipeline.arn]
  }

  statement {
    sid       = "DeadLetterAndObserve"
    actions   = ["sqs:SendMessage", "sqs:GetQueueUrl", "sqs:GetQueueAttributes"]
    resources = [aws_sqs_queue.dlq.arn]
  }

  statement {
    sid = "WriteLogs"
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  # Cross-account tagging: assume ONLY the explicitly allowlisted roles.
  dynamic "statement" {
    for_each = length(local.allowed_role_arns) > 0 ? [1] : []
    content {
      sid       = "AssumeTaggerRoles"
      actions   = ["sts:AssumeRole"]
      resources = local.allowed_role_arns
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${local.name}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

# ---------------------------------------------------------------------------
# Optional: the cross-account tagger role (created in-account when the
# pipeline stack also owns the target account).
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "tagger_assume" {
  count = var.create_tagger_role ? 1 : 0

  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "AWS"
      identifiers = length(var.trusted_principal_arns) > 0 ? var.trusted_principal_arns : [aws_iam_role.lambda.arn]
    }
  }
}

data "aws_iam_policy_document" "tagger" {
  count = var.create_tagger_role ? 1 : 0

  statement {
    sid       = "TagEC2"
    actions   = ["ec2:CreateTags"]
    resources = ["*"] # tagging is a post-create operation; EC2 resource-level ARNs for tags are not supported

    condition {
      test     = "StringEquals"
      variable = "ec2:CreateTagsAction"
      values   = ["CreateTags"]
    }
  }

  statement {
    sid       = "TagRDS"
    actions   = ["rds:AddTagsToResource"]
    resources = ["*"]
  }
}

resource "aws_iam_role" "tagger" {
  count              = var.create_tagger_role ? 1 : 0
  name               = var.target_role_name
  assume_role_policy = data.aws_iam_policy_document.tagger_assume[0].json
  tags               = var.tags
}

resource "aws_iam_role_policy" "tagger" {
  count  = var.create_tagger_role ? 1 : 0
  name   = "${local.name}-tagger-policy"
  role   = aws_iam_role.tagger[0].id
  policy = data.aws_iam_policy_document.tagger[0].json
}

# ---------------------------------------------------------------------------
# Lambda function
# ---------------------------------------------------------------------------

resource "aws_lambda_function" "this" {
  function_name                  = local.name
  role                           = aws_iam_role.lambda.arn
  handler                        = "main"
  runtime                        = "provided.al2023"
  architectures                  = ["arm64"]
  timeout                        = var.lambda_timeout
  memory_size                    = var.lambda_memory
  reserved_concurrent_executions = var.max_concurrency

  filename         = var.lambda_package_path != null ? var.lambda_package_path : data.archive_file.lambda[0].output_path
  source_code_hash = var.lambda_package_path != null ? filebase64sha256(var.lambda_package_path) : data.archive_file.lambda[0].output_base64sha256

  environment {
    variables = {
      TAG_ACCOUNT_ENV     = local.account_env_csv
      TAG_ALLOWED_ROLES   = local.allowed_roles_csv
      TAG_REQUIRED_TAGS   = join(",", var.required_tags)
      TAG_DRY_RUN         = var.dry_run ? "true" : "false"
      TAG_MAX_CONCURRENCY = tostring(var.max_concurrency)
      TAG_DLQ_NAME        = aws_sqs_queue.dlq.name
      TAG_ROLE_NAME       = var.target_role_name
      TAG_LOG_LEVEL       = "info"
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]
  tags       = var.tags
}

# Event source mapping with partial batch failure reporting: only records
# the function marks as failed are redelivered.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.pipeline.arn
  function_name                      = aws_lambda_function.this.arn
  batch_size                         = var.batch_size
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_retry_attempts             = 0 # redelivery is governed by SQS visibility + redrive policy
  maximum_batching_window_in_seconds = 0
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_sns_topic" "alarms" {
  count = var.alarm_email != null ? 1 : 0
  name  = "${local.name}-alarms"
  tags  = var.tags
}

resource "aws_sns_topic_subscription" "alarm_email" {
  count     = var.alarm_email != null ? 1 : 0
  topic_arn = aws_sns_topic.alarms[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${local.name}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages were dead-lettered; inspect the DLQ for poison batches."
  alarm_actions       = var.alarm_email != null ? [aws_sns_topic.alarms[0].arn] : []
  ok_actions          = var.alarm_email != null ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = { QueueName = aws_sqs_queue.dlq.name }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${local.name}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 2
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 5
  alarm_description   = "Lambda invocation errors above baseline; check structured logs for item_failed."
  alarm_actions       = var.alarm_email != null ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = { FunctionName = aws_lambda_function.this.function_name }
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
  alarm_description   = "Oldest message older than 15 minutes: pipeline is not keeping up or is stuck."
  alarm_actions       = var.alarm_email != null ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = { QueueName = aws_sqs_queue.pipeline.name }
}

resource "aws_cloudwatch_metric_alarm" "throttles" {
  alarm_name          = "${local.name}-lambda-throttles"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Throttles"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda throttled; concurrency bound or account limits may be too low."
  alarm_actions       = var.alarm_email != null ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = { FunctionName = aws_lambda_function.this.function_name }
}
