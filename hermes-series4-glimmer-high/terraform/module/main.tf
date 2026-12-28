# Reusable module: EventBridge rule -> SQS -> Go Lambda tag-compliance.
# Deploy in the handler account. Cross-account roles live in the target
# accounts (see terraform/examples/cross-account-role) and are referenced
# here only as an allowlist (role_arn_by_account).

# --- Dead-letter queue first: the main queue's redrive policy references it.
resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  sqs_managed_sse_enabled   = true
  message_retention_seconds = 1209600 # 14 days, for inspection and redrive
}

resource "aws_sqs_queue" "main" {
  name                       = var.name_prefix
  sqs_managed_sse_enabled    = true
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
}

# Queue policy: only the EventBridge rule may send to this queue.
resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AllowEventBridgeRuleToSend"
      Effect    = "Allow"
      Principal = { Service = "events.amazonaws.com" }
      Action    = "sqs:SendMessage"
      Resource  = aws_sqs_queue.main.arn
      Condition = {
        ArnEquals = {
          "aws:SourceArn" = [
            aws_cloudwatch_event_rule.tag_events_ec2.arn,
            aws_cloudwatch_event_rule.tag_events_rds.arn,
          ]
        }
      }
    }]
  })
}

# --- EventBridge: CloudTrail API events (delivered to EventBridge by
# CloudTrail automatically in the source account/region) are filtered here.
# Two rules, one per service: a single pattern with eventSource and
# eventName arrays would cross-match (e.g. ec2 + CreateDBInstance).
resource "aws_cloudwatch_event_rule" "tag_events_ec2" {
  name        = "${var.name_prefix}-cloudtrail-ec2"
  description = "CloudTrail EC2 RunInstances and CreateVolume events"
  event_pattern = jsonencode({
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = ["ec2.amazonaws.com"]
      eventName   = ["RunInstances", "CreateVolume"]
      readOnly    = [false]
    }
  })
}

resource "aws_cloudwatch_event_rule" "tag_events_rds" {
  name        = "${var.name_prefix}-cloudtrail-rds"
  description = "CloudTrail RDS CreateDBInstance events"
  event_pattern = jsonencode({
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = ["rds.amazonaws.com"]
      eventName   = ["CreateDBInstance"]
      readOnly    = [false]
    }
  })
}

resource "aws_cloudwatch_event_target" "sqs_ec2" {
  rule      = aws_cloudwatch_event_rule.tag_events_ec2.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
}

resource "aws_cloudwatch_event_target" "sqs_rds" {
  rule      = aws_cloudwatch_event_rule.tag_events_rds.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
}

# --- Lambda execution role: least privilege for the handler account.
# CreateTags / AddTagsToResource cannot be resource-scoped to a specific
# instance or DB instance; that residual wildcard is documented in the
# README. AssumeRole is restricted to the allowlisted role ARNs.
resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-lambda-role"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "lambda" {
  name = "${var.name_prefix}-lambda-policy"
  role = aws_iam_role.lambda.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "Logs"
        Effect = "Allow"
        Action = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = [
          "arn:aws:logs:${data.aws_region.current.region}:${var.handler_account_id}:log-group:/aws/lambda/${var.name_prefix}*"
        ]
      },
      {
        Sid    = "ReceiveFromQueue"
        Effect = "Allow"
        Action = [
          "sqs:ReceiveMessage",
          "sqs:DeleteMessage",
          "sqs:GetQueueAttributes",
          "sqs:ChangeMessageVisibility",
        ]
        Resource = [aws_sqs_queue.main.arn]
      },
      {
        Sid    = "TagHandlerAccountResources"
        Effect = "Allow"
        Action = [
          "ec2:DescribeInstances",
          "ec2:DescribeVolumes",
          "ec2:CreateTags",
          "rds:DescribeDBInstances",
          "rds:AddTagsToResource",
        ]
        Resource = ["*"]
      },
      {
        Sid    = "AssumeAllowlistedCrossAccountRoles"
        Effect = "Allow"
        Action = "sts:AssumeRole"
        # Only the allowlisted role ARNs. If the map is empty this statement
        # is still emitted with an empty Resource list; the Lambda then
        # never attempts cross-account access.
        Resource = distinct(values(var.role_arn_by_account))
      },
    ]
  })
}

data "aws_region" "current" {}

resource "aws_lambda_function" "tagger" {
  function_name = var.name_prefix
  role          = aws_iam_role.lambda.arn
  package_type  = "Zip"
  runtime       = "provided.al2023"
  handler       = "bootstrap"
  architectures = ["x86_64"]

  filename         = var.lambda_artifact_path
  source_code_hash = filebase64sha256(var.lambda_artifact_path)

  memory_size = var.lambda_memory_mb
  timeout     = var.lambda_timeout_seconds

  environment {
    variables = {
      TAG_DRY_RUN            = var.dry_run ? "true" : "false"
      TAG_MANAGEDBY          = var.managed_by
      TAG_HANDLER_ACCOUNT_ID = var.handler_account_id
      TAG_ENV_MAP            = jsonencode(var.environment_by_account)
      TAG_ROLE_MAP           = jsonencode(var.role_arn_by_account)
    }
  }
}

# Event source mapping with partial batch failure reporting: only records
# the handler reports in batchItemFailures are retried; the rest are deleted.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagger.arn
  batch_size                         = var.sqs_batch_size
  maximum_batching_window_in_seconds = var.sqs_maximum_batching_window_seconds
  function_response_types            = ["ReportBatchItemFailures"]
  enabled                            = true
}

# --- Alarms ---
resource "aws_cloudwatch_metric_alarm" "dlq_messages" {
  count = var.alarm_enabled ? 1 : 0

  alarm_name          = "${var.name_prefix}-dlq-not-empty"
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Sum"
  threshold           = var.dlq_alarm_threshold
  treat_missing_data  = "notBreaching"
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  alarm_description = "Messages reached the tag-compliance DLQ; inspect and redrive."
  alarm_actions     = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  count = var.alarm_enabled ? 1 : 0

  alarm_name          = "${var.name_prefix}-lambda-errors"
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 1
  treat_missing_data  = "notBreaching"
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
  alarm_description = "Tag-compliance Lambda invocation errors."
  alarm_actions     = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  count = var.alarm_enabled ? 1 : 0

  alarm_name          = "${var.name_prefix}-queue-oldest-message"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  treat_missing_data  = "notBreaching"
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
  alarm_description = "Messages are ageing in the tag-compliance queue; the Lambda may be failing or throttled."
  alarm_actions     = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}
