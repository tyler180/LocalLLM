terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = { source = "hashicorp/aws", version = ">= 5.0" }
  }
}

variable "name_prefix" {
  type    = string
  default = "tag-pipeline"
}
variable "aws_region" {
  type = string
}
variable "event_bus_name" {
  type    = string
  default = "default"
}
variable "lambda_zip_path" {
  type = string
}
variable "account_environments_json" {
  type = string
}
variable "allowed_role_arns" {
  type = list(string)
}
variable "role_arn_by_account_json" {
  type    = string
  default = "{}"
}
variable "dry_run" {
  type    = bool
  default = true
}
variable "managed_by" {
  type    = string
  default = "tag-pipeline"
}
variable "alarm_email" {
  type    = string
  default = ""
}

locals {
  tags = { ManagedBy = var.managed_by, Component = "tag-pipeline" }
}

# --- Queues: main + DLQ, redrive after 3 receives ---
resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = 1209600
  tags                      = local.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name_prefix}-queue"
  visibility_timeout_seconds = 120
  message_retention_seconds  = 86400
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = 3
  })
  tags = local.tags
}

# Queue policy: only the EventBridge rule (this account) may send.
data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AllowEventBridgeSend"
      Effect    = "Allow"
      Principal = { Service = "events.amazonaws.com" }
      Action    = "sqs:SendMessage"
      Resource  = aws_sqs_queue.main.arn
      Condition = { ArnEquals = { "aws:SourceArn" = aws_cloudwatch_event_rule.tag_events_allowlist.arn } }
    }]
  })
}

# --- EventBridge: explicit allowlist of the three supported API calls ---
resource "aws_cloudwatch_event_rule" "tag_events_allowlist" {
  name           = "${var.name_prefix}-tag-events-allowlist"
  event_bus_name = var.event_bus_name
  event_pattern = jsonencode({
    source      = ["aws.ec2", "aws.rds"]
    detail_type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
}

resource "aws_cloudwatch_event_target" "to_queue" {
  rule           = aws_cloudwatch_event_rule.tag_events_allowlist.name
  event_bus_name = var.event_bus_name
  arn            = aws_sqs_queue.main.arn
  target_id      = "sqs"
}

# --- Lambda: least-privilege role ---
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
  tags = local.tags
}

resource "aws_iam_role_policy" "lambda" {
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "SQSReceive"
        Effect   = "Allow"
        Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
        Resource = [aws_sqs_queue.main.arn]
      },
      {
        Sid      = "EC2Tag"
        Effect   = "Allow"
        Action   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
        Resource = ["*"]
      },
      {
        Sid      = "RDSTag"
        Effect   = "Allow"
        Action   = ["rds:DescribeDBInstances", "rds:ListTagsForResource", "rds:AddTagsToResource"]
        Resource = ["*"]
      },
      {
        Sid      = "AssumeCrossAccount"
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = var.allowed_role_arns
      }
    ]
  })
}

resource "aws_lambda_function" "tagger" {
  function_name = "${var.name_prefix}-tagger"
  role          = aws_iam_role.lambda.arn
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = ["arm64"]
  filename      = var.lambda_zip_path
  timeout       = 60
  environment {
    variables = {
      DRY_RUN                   = var.dry_run ? "true" : "false"
      MANAGED_BY                = var.managed_by
      ACCOUNT_ENVIRONMENTS_JSON = var.account_environments_json
      ALLOWED_ROLE_ARNS         = join(",", var.allowed_role_arns)
      ROLE_ARN_BY_ACCOUNT_JSON  = var.role_arn_by_account_json
    }
  }
  tags = local.tags
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagger.arn
  batch_size                         = 10
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]
  enabled                            = true
}

# --- Alarms ---
resource "aws_cloudwatch_metric_alarm" "dlq" {
  alarm_name          = "${var.name_prefix}-dlq-not-empty"
  namespace           = "AWS/SQS"
  metric_name         = "ApproximateNumberOfMessagesVisible"
  dimensions          = { QueueName = aws_sqs_queue.dlq.name }
  statistic           = "Maximum"
  period              = 60
  evaluation_periods  = 1
  threshold           = 0
  comparison_operator = "GreaterThanThreshold"
  treat_missing_data  = "notBreaching"
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name_prefix}-lambda-errors"
  namespace           = "AWS/Lambda"
  metric_name         = "Errors"
  dimensions          = { FunctionName = aws_lambda_function.tagger.function_name }
  statistic           = "Sum"
  period              = 300
  evaluation_periods  = 1
  threshold           = 0
  comparison_operator = "GreaterThanThreshold"
}

output "queue_url" { value = aws_sqs_queue.main.id }
output "dlq_url" { value = aws_sqs_queue.dlq.id }
output "function_name" { value = aws_lambda_function.tagger.function_name }
