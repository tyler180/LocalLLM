# Tag compliance pipeline: EventBridge rule -> SQS -> Lambda (Go, SDK v2).
#
# Flow:
#   CloudTrail (org) -> EventBridge default bus -> SQS main queue
#     -> Lambda ESM (partial batch failures) -> cross-account tagging
#   Failures redrive to a DLQ after dlq_max_receive_count attempts.

locals {
  name   = var.name
  region = data.aws_region.current.region

  # JSON config consumed by the Lambda via environment variables.
  account_environments_json = jsonencode(var.account_environments)
  cross_account_roles_json  = jsonencode(var.cross_account_role_arns)

  source_accounts = length(var.event_source_accounts) > 0 ? var.event_source_accounts : [var.pipeline_account_id]
}

data "aws_region" "current" {}
data "aws_caller_identity" "current" {}

# ---------------------------------------------------------------------------
# Dead-letter queue
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = var.dlq_message_retention_seconds
  tags                      = var.tags
}

# ---------------------------------------------------------------------------
# Main queue with redrive policy pointing at the DLQ
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-events"
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  message_retention_seconds  = var.queue_message_retention_seconds
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.dlq_max_receive_count
  })
  tags = var.tags
}

# Allow EventBridge in the source accounts to deliver to the queue.
data "aws_iam_policy_document" "queue_ingress" {
  statement {
    sid     = "AllowEventBridgePublish"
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
      values = [
        "arn:aws:events:${local.region}:${var.pipeline_account_id}:rule/${local.name}-*",
      ]
    }

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = local.source_accounts
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_ingress.json
}

# ---------------------------------------------------------------------------
# EventBridge rule: only the creation events we enforce tags on
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "creation_events" {
  name           = "${local.name}-creation-events"
  description    = "CloudTrail creation events requiring tag enforcement"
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
  rule      = aws_cloudwatch_event_rule.creation_events.name
  target_id = "tag-pipeline-queue"
  arn       = aws_sqs_queue.main.arn

  # The queue policy must exist before EventBridge can deliver.
  depends_on = [aws_sqs_queue_policy.main]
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
  name               = "${local.name}-lambda"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda_permissions" {
  # Consume the queue.
  statement {
    sid       = "QueueConsume"
    actions   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:GetQueueUrl", "sqs:ChangeMessageVisibility"]
    resources = [aws_sqs_queue.main.arn]
  }

  # Write structured logs.
  statement {
    sid = "Logs"
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  # Assume only the explicitly allowlisted member-account roles.
  dynamic "statement" {
    for_each = length(var.cross_account_role_arns) > 0 ? [1] : []
    content {
      sid       = "AssumeMemberRoles"
      actions   = ["sts:AssumeRole"]
      resources = values(var.cross_account_role_arns)
    }
  }

  # Tag EC2 instances and volumes; describe is needed to diff existing tags.
  statement {
    sid = "EC2Tagging"
    actions = [
      "ec2:CreateTags",
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
    ]
    resources = ["*"]

    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = var.regions
    }
  }

  # RDS tagging (AddTagsToResource / ListTagsForResource are not
  # resource-scannable; scope by region instead).
  statement {
    sid = "RDSTagging"
    actions = [
      "rds:AddTagsToResource",
      "rds:ListTagsForResource",
      "rds:DescribeDBInstances",
    ]
    resources = ["*"]

    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = var.regions
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${local.name}-lambda"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_permissions.json
}

# ---------------------------------------------------------------------------
# Lambda function + log group + event source mapping
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.lambda_log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "pipeline" {
  function_name    = local.name
  role             = aws_iam_role.lambda.arn
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  filename         = var.lambda_package_path
  source_code_hash = filebase64sha256(var.lambda_package_path)
  timeout          = var.lambda_timeout_seconds
  memory_size      = var.lambda_memory_mb

  architectures = ["arm64"]

  # Hard cap on pipeline concurrency (matches the in-function worker bound).
  reserved_concurrent_executions = 5

  environment {
    variables = {
      OWN_ACCOUNT_ID            = var.pipeline_account_id
      MANAGED_BY                = var.managed_by
      DRY_RUN                   = var.dry_run ? "true" : "false"
      ACCOUNT_ENVIRONMENTS_JSON = local.account_environments_json
      CROSS_ACCOUNT_ROLES_JSON  = local.cross_account_roles_json
      MAX_CONCURRENCY           = "5"
      LOG_LEVEL                 = "info"
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]

  tags = var.tags
}

# Event source mapping with partial batch failure reporting so only failed
# messages are redelivered. Overall pipeline concurrency is capped by the
# Lambda reserved concurrency (see aws_lambda_function.reserved_concurrent_executions).
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.pipeline.arn
  batch_size                         = 10
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_batching_window_in_seconds = 5
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_sns_topic" "alarms" {
  name = "${local.name}-alarms"
  tags = var.tags
}

resource "aws_sns_topic_subscription" "alarm_email" {
  count     = var.alarm_email != null ? 1 : 0
  topic_arn = aws_sns_topic.alarms.arn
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
  alarm_description   = "Messages reached the dead-letter queue; inspect and redrive after fixing the cause."
  alarm_actions       = [aws_sns_topic.alarms.arn]
  ok_actions          = [aws_sns_topic.alarms.arn]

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
  alarm_description   = "Oldest event is older than 15 minutes; the pipeline is falling behind."
  alarm_actions       = [aws_sns_topic.alarms.arn]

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
  alarm_description   = "Lambda invocations are failing."
  alarm_actions       = [aws_sns_topic.alarms.arn]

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
  alarm_description   = "Lambda is being throttled; consider raising reserved concurrency or batch size."
  alarm_actions       = [aws_sns_topic.alarms.arn]

  dimensions = {
    FunctionName = aws_lambda_function.pipeline.function_name
  }
}