terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
    archive = {
      source  = "hashicorp/archive"
      version = ">= 2.4"
    }
  }
}

# ---------------------------------------------------------------------------
# DLQ: messages that exhaust redrive attempts land here for operator review.
# ---------------------------------------------------------------------------
resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-tag-pipeline-dlq"
  message_retention_seconds = var.dlq_retention_seconds
}

# ---------------------------------------------------------------------------
# Main processing queue.
# ---------------------------------------------------------------------------
resource "aws_sqs_queue" "main" {
  name                       = "${var.name_prefix}-tag-pipeline"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = var.queue_retention_seconds
  receive_wait_time_seconds  = 10 # long poll: fewer empty receives, cheaper

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
}

# Only EventBridge in this account may enqueue.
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
      values   = [aws_cloudwatch_event_rule.cloudtrail_events.arn]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_policy.json
}

# ---------------------------------------------------------------------------
# EventBridge rule: only the three creation events, only this account's
# CloudTrail bus events.
# ---------------------------------------------------------------------------
resource "aws_cloudwatch_event_rule" "cloudtrail_events" {
  name           = "${var.name_prefix}-tag-pipeline-events"
  description    = "Capture EC2/RDS creation events for tag enforcement"
  event_bus_name = var.event_bus_name

  event_pattern = jsonencode({
    source      = ["aws.ec2", "aws.rds"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule           = aws_cloudwatch_event_rule.cloudtrail_events.name
  target_id      = "tag-pipeline-queue"
  arn            = aws_sqs_queue.main.arn
  event_bus_name = var.event_bus_name
}

# ---------------------------------------------------------------------------
# Lambda function package. Build first (make build) so build/tagger.zip
# exists; lambda_zip_path points at it.
# ---------------------------------------------------------------------------
data "archive_file" "lambda" {
  type        = "zip"
  source_file = var.lambda_zip_path
  output_path = "${path.module}/build/tagger-packaged.zip"
}

resource "aws_lambda_function" "tagger" {
  function_name    = "${var.name_prefix}-tag-pipeline"
  role             = aws_iam_role.lambda.arn
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  filename         = data.archive_file.lambda.output_path
  source_code_hash = data.archive_file.lambda.output_base64sha256
  timeout          = var.lambda_timeout_seconds
  memory_size      = 256

  environment {
    variables = {
      PIPELINE_ACCOUNT = var.pipeline_account
      MANAGED_BY       = var.managed_by
      ACCOUNT_ENV_MAP  = join(",", [for k, v in var.account_environment : "${k}=${v}"])
      ROLE_ALLOWLIST   = join(",", [for k, v in var.cross_account_roles : "${k}=${v}"])
      DRY_RUN          = var.dry_run ? "true" : "false"
      MAX_CONCURRENCY  = tostring(var.max_concurrency)
    }
  }

  # Least privilege: no VPC, no inline policies beyond what the role grants.
  layers = []
}

# ---------------------------------------------------------------------------
# Event source mapping with partial batch failure reporting.
# ---------------------------------------------------------------------------
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagger.arn
  enabled                            = true
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = var.batching_window_seconds
  function_response_types            = ["ReportBatchItemFailures"]

  # Hard concurrency bound: at most five concurrent Lambda invocations.
  scaling_config {
    maximum_concurrency = var.max_concurrency
  }
}

# ---------------------------------------------------------------------------
# IAM: pipeline role (queue consume + assume allowlisted target roles + logs)
# with tightly scoped EC2/RDS tag permissions.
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
  name               = "${var.name_prefix}-tag-pipeline-lambda"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
}

data "aws_iam_policy_document" "lambda_policy" {
  statement {
    sid       = "ConsumeQueue"
    actions   = ["sqs:ReceiveMessage", "sqs:ChangeMessageVisibility", "sqs:GetQueueAttributes", "sqs:GetQueueUrl"]
    resources = [aws_sqs_queue.main.arn]
  }

  statement {
    sid       = "ReadDLQ"
    actions   = ["sqs:GetQueueAttributes"]
    resources = [aws_sqs_queue.dlq.arn]
  }

  statement {
    sid     = "AssumeTargetRoles"
    actions = ["sts:AssumeRole"]
    # Only the explicitly allowlisted cross-account roles; ExternalId pins
    # the confused-deputy surface (the SQS queue ARN doubles as allow context).
    resources = distinct(values(var.cross_account_roles))
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [var.pipeline_account]
    }
  }

  statement {
    sid       = "EC2TagOperations"
    actions   = ["ec2:DescribeTags", "ec2:CreateTags"]
    resources = ["*"] # EC2 tagging is not resource-scoped below the API
    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = var.allowed_regions
    }
  }

  statement {
    sid       = "RDSTagOperations"
    actions   = ["rds:ListTagsForResource", "rds:AddTagsToResource"]
    resources = ["*"] # RDS tag APIs require wildcard; scoped by region condition
    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = var.allowed_regions
    }
  }

  statement {
    sid       = "Logs"
    actions   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["arn:aws:logs:${var.aws_region}:${var.pipeline_account}:*"]
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${var.name_prefix}-tag-pipeline-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_policy.json
}

# ---------------------------------------------------------------------------
# Alarms.
# ---------------------------------------------------------------------------
resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${var.name_prefix}-tag-pipeline-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages exhausted redrive attempts and landed on the DLQ"
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  alarm_actions = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
  ok_actions    = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}

resource "aws_cloudwatch_metric_alarm" "queue_backlog" {
  alarm_name          = "${var.name_prefix}-tag-pipeline-backlog"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 2
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = var.backlog_age_threshold_seconds
  alarm_description   = "Oldest message waiting longer than threshold; pipeline may be stalled"
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
  alarm_actions = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name_prefix}-tag-pipeline-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda invocation errors"
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
  alarm_actions = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}

resource "aws_cloudwatch_metric_alarm" "lambda_throttles" {
  alarm_name          = "${var.name_prefix}-tag-pipeline-throttles"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Throttles"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda throttled (concurrency cap or account limits)"
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
  alarm_actions = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}