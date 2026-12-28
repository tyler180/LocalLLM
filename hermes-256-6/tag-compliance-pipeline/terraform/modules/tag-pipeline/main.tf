locals {
  name = "${var.name}-${var.environment}"

  common_tags = merge(
    {
      Environment = var.environment
      ManagedBy   = "terraform"
      Project     = "tag-compliance-pipeline"
    },
    var.tags,
  )

  # Render the account->environment mapping into the env-var format the
  # processor understands: "acct1=dev,acct2=prod".
  environment_by_account_env = join(",", [
    for k, v in var.environment_by_account : "${k}=${v}"
  ])

  lambda_env = {
    TAGPIPE_ENVIRONMENT_BY_ACCOUNT = local.environment_by_account_env
    TAGPIPE_ALLOWED_ROLE_ARNS      = join(",", var.allowed_assumed_role_arns)
    TAGPIPE_REQUIRED_TAGS          = join(",", var.required_tags)
    TAGPIPE_DEFAULT_MANAGEDBY      = var.default_managedby
    TAGPIPE_DRY_RUN                = var.dry_run ? "true" : "false"
    TAGPIPE_MAX_CONCURRENCY        = tostring(var.max_concurrency)
    TAGPIPE_LOG_JSON               = "true"
    TAGPIPE_PIPELINE_ACCOUNT_ID    = data.aws_caller_identity.current.account_id
  }
}

data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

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
  count              = var.lambda_role_arn == "" ? 1 : 0
  name               = "${local.name}-lambda"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = local.common_tags
}

locals {
  lambda_role_arn = var.lambda_role_arn != "" ? var.lambda_role_arn : aws_iam_role.lambda[0].arn
}

data "aws_iam_policy_document" "lambda_policy" {
  # CloudWatch Logs
  statement {
    sid = "WriteLogs"
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  # SQS consumption is granted to the event source mapping service principal,
  # but the function also needs queue attributes for diagnostics.
  statement {
    sid       = "ReadQueueAttributes"
    actions   = ["sqs:GetQueueAttributes", "sqs:GetQueueUrl"]
    resources = [aws_sqs_queue.main.arn]
  }

  # EC2 tag read/write. Scoped to taggable resources; resource-level
  # restrictions for CreateTags are not supported by EC2 IAM, so this is
  # intentionally narrow on actions only.
  statement {
    sid = "Ec2Tagging"
    actions = [
      "ec2:CreateTags",
      "ec2:DescribeTags",
    ]
    resources = ["*"]
  }

  # RDS tag read/write.
  statement {
    sid = "RdsTagging"
    actions = [
      "rds:AddTagsToResource",
      "rds:ListTagsForResource",
      "rds:DescribeDBInstances",
    ]
    resources = ["*"]
  }

  # Cross-account role assumption, restricted to the configured allowlist.
  dynamic "statement" {
    for_each = length(var.allowed_assumed_role_arns) > 0 ? [1] : []
    content {
      sid       = "AssumeCrossAccountRoles"
      actions   = ["sts:AssumeRole"]
      resources = var.allowed_assumed_role_arns
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  count  = var.lambda_role_arn == "" ? 1 : 0
  name   = "${local.name}-lambda"
  role   = aws_iam_role.lambda[0].id
  policy = data.aws_iam_policy_document.lambda_policy.json
}

# ---------------------------------------------------------------------------
# Lambda function + log group
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.lambda_function_name}"
  retention_in_days = var.log_retention_days
  tags              = local.common_tags
}

data "archive_file" "lambda" {
  type        = "zip"
  source_file = var.lambda_package_path
  output_path = "${path.module}/.build/${var.lambda_function_name}.zip"
}

resource "aws_lambda_function" "processor" {
  function_name    = var.lambda_function_name
  role             = local.lambda_role_arn
  architectures    = [var.lambda_architecture]
  memory_size      = var.lambda_memory_mb
  timeout          = var.lambda_timeout_seconds
  handler          = "bootstrap" # Go binary; handler name is ignored
  runtime          = "provided.al2023"
  filename         = data.archive_file.lambda.output_path
  source_code_hash = data.archive_file.lambda.output_base64sha256
  environment {
    variables = local.lambda_env
  }
  tags = local.common_tags

  depends_on = [aws_cloudwatch_log_group.lambda]
}

# ---------------------------------------------------------------------------
# SQS: main queue + DLQ with redrive
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = 1209600 # 14 days
  tags                      = local.common_tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-events"
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  message_retention_seconds  = 345600 # 4 days
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.queue_max_receive_count
  })
  tags = local.common_tags
}

# Allow EventBridge (and nothing else) to enqueue onto the main queue.
data "aws_iam_policy_document" "queue_policy" {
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
      values   = [aws_cloudwatch_event_rule.tag_events.arn]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_policy.json
}

# ---------------------------------------------------------------------------
# EventBridge rule: CloudTrail API calls -> queue
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "tag_events" {
  name        = "${local.name}-tag-events"
  description = "Forward CloudTrail resource-creation API calls to the tag pipeline queue."
  event_pattern = jsonencode(merge(
    {
      source      = ["aws.ec2", "aws.rds"]
      detail-type = ["AWS API Call via CloudTrail"]
      detail = {
        eventName = var.event_pattern_event_names
      }
    },
    length(var.event_pattern_account_ids) > 0 ? { account = var.event_pattern_account_ids } : {},
  ))
  tags = local.common_tags
}

resource "aws_cloudwatch_event_target" "queue" {
  rule = aws_cloudwatch_event_rule.tag_events.name
  arn  = aws_sqs_queue.main.arn
}

# ---------------------------------------------------------------------------
# Event source mapping: SQS -> Lambda with partial batch failure reporting
# ---------------------------------------------------------------------------

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.processor.arn
  batch_size                         = 10
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_retry_attempts             = 4
  maximum_batching_window_in_seconds = 5
  # Note: ESM has no maximum_concurrency attribute. Concurrency is bounded
  # two ways: the Lambda's internal worker pool (max 5 in-flight tag
  # mutations, enforced in code and covered by tests), and optionally
  # reserved concurrency configured on the function itself.
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${local.name}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages reached the dead-letter queue: manual triage required."
  alarm_actions       = var.alarm_sns_topic_arn == "" ? [] : [var.alarm_sns_topic_arn]
  ok_actions          = var.alarm_sns_topic_arn == "" ? [] : [var.alarm_sns_topic_arn]
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  tags = local.common_tags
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
  alarm_description   = "Lambda invocation errors above threshold."
  alarm_actions       = var.alarm_sns_topic_arn == "" ? [] : [var.alarm_sns_topic_arn]
  dimensions = {
    FunctionName = aws_lambda_function.processor.function_name
  }
  tags = local.common_tags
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
  alarm_description   = "Oldest message older than 15 minutes: pipeline is behind or stuck."
  alarm_actions       = var.alarm_sns_topic_arn == "" ? [] : [var.alarm_sns_topic_arn]
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
  tags = local.common_tags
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
  alarm_description   = "Lambda invocation throttling detected (concurrency limit or account limits)."
  alarm_actions       = var.alarm_sns_topic_arn == "" ? [] : [var.alarm_sns_topic_arn]
  dimensions = {
    FunctionName = aws_lambda_function.processor.function_name
  }
  tags = local.common_tags
}