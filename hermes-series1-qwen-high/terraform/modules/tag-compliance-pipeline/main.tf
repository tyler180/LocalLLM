# -----------------------------------------------------------------------------
# Tag compliance pipeline: EventBridge -> SQS (+DLQ) -> Go Lambda ESM.
# -----------------------------------------------------------------------------

data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

locals {
  name = var.name_prefix

  # Serialise the account map into the Lambda environment as key=value,key=value.
  account_env_string = join(",", [
    for k, v in var.account_environments : "${k}=${v}"
  ])
}

# ---------------------------------------------------------------------------
# DLQ
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = var.queue_retention_seconds
  receive_wait_time_seconds = 0
  kms_master_key_id         = var.create_kms_key ? "alias/aws/sqs" : null
  sqs_managed_sse_enabled   = !var.create_kms_key

  tags = merge(var.tags, { Name = "${local.name}-dlq" })
}

# ---------------------------------------------------------------------------
# Main queue with redrive policy pointing at the DLQ
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-queue"
  message_retention_seconds  = var.queue_retention_seconds
  visibility_timeout_seconds = var.queue_visibility_timeout
  receive_wait_time_seconds  = 10 # long poll
  kms_master_key_id          = var.create_kms_key ? "alias/aws/sqs" : null
  sqs_managed_sse_enabled    = !var.create_kms_key

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.queue_max_receive_count
  })

  tags = merge(var.tags, { Name = "${local.name}-queue" })
}

# ---------------------------------------------------------------------------
# EventBridge rule + permission for the queue
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "create_events" {
  name           = "${local.name}-rule"
  description    = "Route CloudTrail resource-creation events to the tag compliance queue"
  event_pattern  = jsonencode(var.event_pattern)
  event_bus_name = var.event_bus_name

  tags = var.tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule      = aws_cloudwatch_event_rule.create_events.name
  target_id = "tag-compliance-queue"
  arn       = aws_sqs_queue.main.arn
}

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
            "aws:SourceArn" = aws_cloudwatch_event_rule.create_events.arn
          }
        }
      }
    ]
  })
}

# ---------------------------------------------------------------------------
# Lambda IAM: execution role, least-privilege policies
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
  name               = "${local.name}-lambda-role"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda_logs" {
  statement {
    effect = "Allow"
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["arn:aws:logs:${data.aws_region.current.name}:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/${local.name}:*"]
  }
}

data "aws_iam_policy_document" "lambda_sqs_consume" {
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

data "aws_iam_policy_document" "lambda_tag_write" {
  # EC2 tagging + describe (instances and volumes). EC2 tagging is not
  # resource-addressable, so Resource = "*" is required by the service.
  statement {
    effect = "Allow"
    actions = [
      "ec2:CreateTags",
      "ec2:DescribeTags",
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
    ]
    resources = ["*"]
  }

  # RDS tagging + describe.
  statement {
    effect = "Allow"
    actions = [
      "rds:AddTagsToResource",
      "rds:ListTagsForResource",
      "rds:DescribeDBInstances",
    ]
    resources = ["*"]
  }
}

data "aws_iam_policy_document" "lambda_assume_roles" {
  # Cross-account assumption is scoped to the configured role ARNs (or the
  # single default role name pattern). The member-account role trust policy
  # remains the authoritative gate on which pipeline roles may assume it.
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole"]
    resources = length(var.cross_account_role_arns) > 0 ? var.cross_account_role_arns : [
      "arn:aws:iam::*:role/${var.default_role_name}"
    ]
  }
}

resource "aws_iam_role_policy" "lambda_logs" {
  name   = "${local.name}-lambda-logs"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_logs.json
}

resource "aws_iam_role_policy" "lambda_sqs" {
  name   = "${local.name}-lambda-sqs"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_sqs_consume.json
}

resource "aws_iam_role_policy" "lambda_tag_write" {
  name   = "${local.name}-lambda-tag-write"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_tag_write.json
}

resource "aws_iam_role_policy" "lambda_assume_roles" {
  name   = "${local.name}-lambda-assume-roles"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_assume_roles.json
}

# ---------------------------------------------------------------------------
# Lambda function + log group
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.lambda_log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "tag_pipeline" {
  function_name    = local.name
  description      = "Enforces tag compliance on resources created via CloudTrail events"
  role             = aws_iam_role.lambda.arn
  handler          = var.lambda_handler
  runtime          = var.lambda_runtime
  architectures    = [var.lambda_architecture]
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  timeout          = var.lambda_timeout
  memory_size      = var.lambda_memory
  publish          = true

  environment {
    variables = {
      TAG_ACCOUNT_ENVIRONMENTS = local.account_env_string
      TAG_REQUIRED_TAGS        = join(",", var.required_tags)
      TAG_DEFAULT_ROLE_NAME    = var.default_role_name
      TAG_DRY_RUN              = "true"
      TAG_MAX_CONCURRENCY      = "5"
      AWS_ACCOUNT_ID           = data.aws_caller_identity.current.account_id
    }
  }

  # Dry-run by default: flip TAG_DRY_RUN to "false" via environment override
  # only after reviewing initial logs.

  depends_on = [aws_cloudwatch_log_group.lambda]

  tags = var.tags
}

resource "aws_lambda_alias" "live" {
  name             = "live"
  function_name    = aws_lambda_function.tag_pipeline.function_name
  function_version = aws_lambda_function.tag_pipeline.version
}

# ---------------------------------------------------------------------------
# Event source mapping with partial batch failure reporting
# ---------------------------------------------------------------------------

# Concurrency cap: reserved concurrency on the function bounds how many
# Lambda environments (and thus in-flight batches) can run at once.
resource "aws_lambda_concurrency" "tag_pipeline" {
  function_name                  = aws_lambda_function.tag_pipeline.function_name
  reserved_concurrent_executions = var.maximum_concurrency
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn        = aws_sqs_queue.main.arn
  function_name           = aws_lambda_alias.live.arn
  batch_size              = var.batch_size
  function_response_types = var.function_response_types
  enabled                 = true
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
  alarm_name          = "${local.name}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages reached the DLQ: tagging failed repeatedly"
  alarm_actions       = length(aws_sns_topic.alarms) > 0 ? [aws_sns_topic.alarms[0].arn] : []
  ok_actions          = length(aws_sns_topic.alarms) > 0 ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }

  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${local.name}-queue-old-messages"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 3
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest message in the compliance queue is older than 15 minutes"
  alarm_actions       = length(aws_sns_topic.alarms) > 0 ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }

  tags = var.tags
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
  alarm_description   = "Lambda invocation errors above threshold"
  alarm_actions       = length(aws_sns_topic.alarms) > 0 ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = {
    FunctionName = aws_lambda_function.tag_pipeline.function_name
  }

  tags = var.tags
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
  alarm_description   = "Lambda was throttled (concurrency limit reached)"
  alarm_actions       = length(aws_sns_topic.alarms) > 0 ? [aws_sns_topic.alarms[0].arn] : []

  dimensions = {
    FunctionName = aws_lambda_function.tag_pipeline.function_name
  }

  tags = var.tags
}