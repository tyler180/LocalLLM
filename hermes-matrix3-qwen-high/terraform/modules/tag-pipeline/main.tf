# -----------------------------------------------------------------------------
# Dead-letter queue and redrive policy
# -----------------------------------------------------------------------------

resource "aws_sqs_queue" "dead_letter" {
  name                      = "${var.name}-dlq"
  message_retention_seconds = 1209600 # 14 days
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name}-queue"
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  message_retention_seconds  = 345600 # 4 days
  receive_wait_time_seconds  = 20     # long poll

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dead_letter.arn
    maxReceiveCount     = var.queue_max_receive_count
  })

  tags = var.tags
}

# Allow EventBridge in member accounts (and this account) to enqueue events.
# Delivery is scoped by aws:SourceAccount so a queue in another account with
# the same name cannot inject messages.
data "aws_iam_policy_document" "queue_ingest" {
  statement {
    sid       = "AllowEventBridgeIngest"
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
      values = length(var.member_account_ids) > 0 ? [
        for acct in var.member_account_ids : "arn:aws:events:*:${acct}:rule/*"
      ] : ["arn:aws:events:*:${data.aws_caller_identity.current.account_id}:rule/*"]
    }

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = length(var.member_account_ids) > 0 ? var.member_account_ids : [data.aws_caller_identity.current.account_id]
    }
  }
}

data "aws_caller_identity" "current" {}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_ingest.json
}

# -----------------------------------------------------------------------------
# Lambda packaging
# -----------------------------------------------------------------------------

data "archive_file" "lambda" {
  type        = "zip"
  source_file = var.lambda_package_path
  output_path = "${path.module}/.build/${var.name}-${var.lambda_source_hash}.zip"
}

# -----------------------------------------------------------------------------
# IAM: Lambda execution role (least privilege)
# -----------------------------------------------------------------------------

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

data "aws_iam_policy_document" "lambda_exec" {
  # Consume the work queue only.
  statement {
    sid       = "ConsumeWorkQueue"
    actions   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:ChangeMessageVisibility"]
    resources = [aws_sqs_queue.main.arn]
  }

  # Write structured logs.
  statement {
    sid       = "WriteLogs"
    actions   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["arn:aws:logs:*:*:*"]
  }

  # Read tags on EC2 instances/volumes and RDS instances. DescribeTags and
  # ListTagsForResource are account-wide APIs; resource scoping is enforced
  # in code by the policy allowlist, not by IAM.
  statement {
    sid       = "ReadResourceTags"
    actions   = ["ec2:DescribeTags", "rds:ListTagsForResource"]
    resources = ["*"]
  }

  # Enforce tags. CreateTags/AddTagsToResource do not support resource-level
  # permissions for these tag keys; cross-account writes happen through the
  # assumed member role instead, so this statement only covers the home
  # account's own resources.
  statement {
    sid       = "ApplyTags"
    actions   = ["ec2:CreateTags", "rds:AddTagsToResource"]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "aws:ResourceAccount"
      values   = [data.aws_caller_identity.current.account_id]
    }
  }

  # Assume the allowlisted member roles for cross-account tagging. The role
  # set is passed in from the account inventory; the runtime allowlist in the
  # policy config is the second gate.
  dynamic "statement" {
    for_each = length(var.cross_account_role_arns) > 0 ? [1] : []
    content {
      sid       = "AssumeMemberRoles"
      actions   = ["sts:AssumeRole"]
      resources = var.cross_account_role_arns
    }
  }
}

resource "aws_iam_role" "lambda" {
  name               = "${var.name}-lambda-role"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${var.name}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_exec.json
}

# -----------------------------------------------------------------------------
# Lambda function
# -----------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${var.name}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "tagger" {
  function_name    = var.name
  role             = aws_iam_role.lambda.arn
  package_type     = "Zip"
  filename         = data.archive_file.lambda.output_path
  source_code_hash = data.archive_file.lambda.output_base64sha256

  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = [var.lambda_architecture]
  timeout       = var.lambda_timeout_seconds
  memory_size   = var.lambda_memory_mb

  environment {
    variables = {
      TAG_POLICY_JSON     = var.policy_json
      TAG_DRY_RUN         = "true"
      TAG_MAX_CONCURRENCY = "5"
      LOG_LEVEL           = "info"
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]

  tags = var.tags
}

# -----------------------------------------------------------------------------
# Event source mapping with partial batch failure reporting
# -----------------------------------------------------------------------------

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn        = aws_sqs_queue.main.arn
  function_name           = aws_lambda_function.tagger.arn
  batch_size              = var.batch_size
  function_response_types = ["ReportBatchItemFailures"]

  scaling_config {
    maximum_concurrency = var.maximum_concurrency
  }

  # No filter criteria: event filtering happens at the EventBridge rule in
  # each member account (see modules/member-events). The queue only ever
  # receives supported CloudTrail API-call events.
}

# -----------------------------------------------------------------------------
# Alarms
# -----------------------------------------------------------------------------

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${var.name}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages reached the dead-letter queue; inspect and redrive per README."
  dimensions = {
    QueueName = aws_sqs_queue.dead_letter.name
  }
  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 2
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 5
  alarm_description   = "Lambda invocation errors above baseline; check structured logs for cause."
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${var.name}-queue-backlog"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 2
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest message older than 15 minutes; pipeline may be throttled or broken."
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
  tags = var.tags
}
