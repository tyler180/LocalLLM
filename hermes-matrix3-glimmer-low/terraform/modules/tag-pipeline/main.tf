terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

variable "name_prefix" {
  type = string
}
variable "lambda_zip_path" {
  type = string
}
variable "account_env_mapping" {
  type        = map(string)
  description = "account_id -> dev|qa|prod"
}
variable "allowed_account_ids" {
  type = list(string)
}
variable "managed_by" {
  type = string
}
variable "dry_run" {
  type    = bool
  default = true
}
variable "role_arn_template" {
  type    = string
  default = "arn:aws:iam::%s:role/TagComplianceRole"
}

locals {
  mapping_json = jsonencode(var.account_env_mapping)
}

# EventBridge rule: CloudTrail API events for the three operations.
resource "aws_cloudwatch_event_rule" "tag_events" {
  name_prefix = var.name_prefix
  event_pattern = jsonencode({
    source      = ["aws.ec2", "aws.rds"]
    detail_type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = [
        { source = ["aws.ec2"], eventName = ["RunInstances", "CreateVolume"] },
      ]
    }
  })
  # Note: a single pattern cannot express per-source eventNames cleanly in
  # all providers; the rule below is widened intentionally and the Lambda
  # re-validates eventName. See README limitations.
}

resource "aws_cloudwatch_event_rule" "rds_events" {
  name_prefix = "${var.name_prefix}-rds"
  event_pattern = jsonencode({
    source      = ["aws.rds"]
    detail_type = ["AWS API Call via CloudTrail"]
    detail      = { eventName = ["CreateDBInstance"] }
  })
}

resource "aws_cloudwatch_event_target" "main" {
  rule      = aws_cloudwatch_event_rule.tag_events.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
}
resource "aws_cloudwatch_event_target" "rds" {
  rule      = aws_cloudwatch_event_rule.rds_events.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
}

resource "aws_sqs_queue" "dlq" {
  name_prefix               = "${var.name_prefix}-dlq-"
  message_retention_seconds = 1209600
}
resource "aws_sqs_queue" "main" {
  name_prefix                = "${var.name_prefix}-"
  visibility_timeout_seconds = 300
  message_retention_seconds  = 1209600
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = 5
  })
}
# Queue policy: only EventBridge may send.
data "aws_caller_identity" "current" {}
data "aws_region" "current" {}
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
    }]
  })
}

resource "aws_iam_role" "lambda" {
  name_prefix = "${var.name_prefix}-lambda-"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Action    = "sts:AssumeRole"
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
    }]
  })
}
resource "aws_iam_role_policy" "lambda" {
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      { Effect = "Allow", Action = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"], Resource = "*" },
      { Effect = "Allow", Action = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"], Resource = aws_sqs_queue.main.arn },
      { Effect = "Allow", Action = ["sts:AssumeRole"], Resource = [for a in var.allowed_account_ids : format(var.role_arn_template, a)] },
    ]
  })
}

resource "aws_lambda_function" "tag" {
  function_name = "${var.name_prefix}-tag-compliance"
  role          = aws_iam_role.lambda.arn
  package_type  = "Zip"
  handler       = "bootstrap"
  runtime       = "go1.x"
  filename      = var.lambda_zip_path
  timeout       = 60
  memory_size   = 256
  environment {
    variables = {
      DRY_RUN             = tostring(var.dry_run)
      MANAGED_BY          = var.managed_by
      ACCOUNT_ENV_MAPPING = local.mapping_json
      ROLE_ARN_TEMPLATE   = var.role_arn_template
    }
  }
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tag.arn
  batch_size                         = 10
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]
  # Polling interval left at default; scaling config optional.
}

resource "aws_cloudwatch_metric_alarm" "dlq" {
  alarm_name          = "${var.name_prefix}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  dimensions          = { QueueName = aws_sqs_queue.dlq.name }
  treat_missing_data  = "notBreaching"
}
resource "aws_cloudwatch_metric_alarm" "errors" {
  alarm_name          = "${var.name_prefix}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  dimensions          = { FunctionName = aws_lambda_function.tag.function_name }
}
