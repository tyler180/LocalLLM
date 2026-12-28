data "aws_caller_identity" "current" {}
data "aws_region" "current" {}
data "aws_partition" "current" {}

# DLQ first
resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = 1209600
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name_prefix}-queue"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = 86400
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
  tags = var.tags
}

# Only the EventBridge rule in this account may send to the queue.
resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AllowEventBridge"
      Effect    = "Allow"
      Principal = { Service = "events.amazonaws.com" }
      Action    = "sqs:SendMessage"
      Resource  = aws_sqs_queue.main.arn
      Condition = {
        ArnEquals = { "aws:SourceArn" = aws_cloudwatch_event_rule.tag_events.arn }
      }
    }]
  })
}

# EventBridge: CloudTrail API events for the three supported operations only.
resource "aws_cloudwatch_event_rule" "tag_events" {
  name_prefix = "${var.name_prefix}-"
  description = "EC2 RunInstances, EBS CreateVolume, RDS CreateDBInstance"
  event_pattern = jsonencode({
    source      = ["aws.ec2", "aws.rds"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = ["ec2.amazonaws.com", "rds.amazonaws.com"]
      eventName   = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
  tags = var.tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule      = aws_cloudwatch_event_rule.tag_events.name
  target_id = "SQS"
  arn       = aws_sqs_queue.main.arn
  input_transformer {
    input_paths = {
      detail = "$.detail"
    }
    input_template = "<detail>"
  }
}

# Lambda execution role: SQS receive/delete only on this queue; STS AssumeRole only into allowlisted accounts.
resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-lambda"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
  tags = var.tags
}

resource "aws_iam_role_policy" "lambda" {
  name = "${var.name_prefix}-lambda"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "arn:${data.aws_partition.current.partition}:logs:${data.aws_region.current.name}:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/*:*"
      },
      {
        Effect   = "Allow"
        Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
        Resource = [aws_sqs_queue.main.arn]
      },
      {
        Effect   = "Allow"
        Action   = ["sts:AssumeRole"]
        Resource = [for acct in var.source_account_ids : "arn:${data.aws_partition.current.partition}:iam::${acct}:role/TagPipelineRole"]
      }
    ]
  })
}

resource "aws_lambda_function" "tag" {
  count         = var.create_lambda ? 1 : 0
  function_name = "${var.name_prefix}-lambda"
  role          = aws_iam_role.lambda.arn
  package_type  = "Zip"
  filename      = var.lambda_zip_path
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  timeout       = var.function_timeout
  architectures = ["arm64"]
  environment {
    variables = {
      TAG_PIPELINE_CONFIG = var.config_json
    }
  }
  tags = var.tags
}

resource "aws_lambda_event_source_mapping" "sqs" {
  count                              = var.create_lambda ? 1 : 0
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tag[0].arn
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = var.maximum_batching_window_in_seconds
  function_response_types            = ["ReportBatchItemFailures"]
  enabled                            = true
}

# Alarms: DLQ depth, Lambda errors, SQS age.
resource "aws_cloudwatch_metric_alarm" "dlq" {
  alarm_name          = "${var.name_prefix}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Average"
  threshold           = 0
  treat_missing_data  = "notBreaching"
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  count               = var.create_lambda ? 1 : 0
  alarm_name          = "${var.name_prefix}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 60
  statistic           = "Sum"
  threshold           = 0
  treat_missing_data  = "notBreaching"
  dimensions = {
    FunctionName = aws_lambda_function.tag[0].function_name
  }
}

resource "aws_cloudwatch_metric_alarm" "oldest_message" {
  alarm_name          = "${var.name_prefix}-oldest-message-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 300
  treat_missing_data  = "notBreaching"
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
}

output "queue_arn" { value = aws_sqs_queue.main.arn }
output "dlq_arn" { value = aws_sqs_queue.dlq.arn }
output "lambda_function_name" { value = var.create_lambda ? aws_lambda_function.tag[0].function_name : null }
output "event_rule_name" { value = aws_cloudwatch_event_rule.tag_events.name }
