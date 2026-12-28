terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "aws"
      version = "~> 5.0"
    }
  }
}

variable "name" { type = string }
variable "aws_region" { type = string }
variable "lambda_zip_path" {
  type    = string
  default = "build/bootstrap.zip"
}
variable "account_env_map" {
  type        = map(string)
  description = "Source account ID -> environment (dev|qa|prod)."
}
variable "allowlisted_role_arns" {
  type    = list(string)
  default = []
}
variable "role_arns" {
  type        = map(string)
  default     = {}
  description = "Source account ID -> role ARN to assume."
}
variable "dry_run" {
  type    = bool
  default = true
}
variable "managed_by" {
  type    = string
  default = "tag-compliance"
}
variable "max_message_age_seconds" {
  type    = number
  default = 86400
}
variable "visibility_timeout_seconds" {
  type    = number
  default = 300
}
variable "max_receive_count" {
  type    = number
  default = 5
}
variable "batch_size" {
  type    = number
  default = 10
}
variable "maximum_batching_window" {
  type    = number
  default = 5
}
variable "alarm_email" {
  type    = string
  default = ""
}

locals {
  account_env_json = jsonencode(var.account_env_map)
  role_arns_json   = jsonencode(var.role_arns)
}

# --- Dead-letter queue (redrive target) ---
resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name}-dlq"
  message_retention_seconds = 1209600
  sqs_managed_sse_enabled   = true
}

resource "aws_sqs_queue_policy" "dlq" {
  queue_url = aws_sqs_queue.dlq.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AllowRedriveFromMainQueue"
      Effect    = "Allow"
      Principal = "*"
      Action    = "SQS:SendMessage"
      Resource  = aws_sqs_queue.dlq.arn
      Condition = { ArnEquals = { "aws:SourceArn" = aws_sqs_queue.main.arn } }
    }]
  })
}

# --- Main queue ---
resource "aws_sqs_queue" "main" {
  name                       = "${var.name}-queue"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = var.max_message_age_seconds
  sqs_managed_sse_enabled    = true
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "AllowEventBridgeSend"
        Effect    = "Allow"
        Principal = { Service = "events.amazonaws.com" }
        Action    = "SQS:SendMessage"
        Resource  = aws_sqs_queue.main.arn
        Condition = { ArnEquals = { "aws:SourceArn" = aws_cloudwatch_event_rule.tag_events.arn } }
      },
      {
        Sid       = "AllowLambdaReceive"
        Effect    = "Allow"
        Principal = { AWS = aws_iam_role.lambda.arn }
        Action    = ["SQS:ReceiveMessage", "SQS:DeleteMessage", "SQS:GetQueueAttributes"]
        Resource  = aws_sqs_queue.main.arn
      }
    ]
  })
}

# --- EventBridge: CloudTrail API events, filtered to handled actions ---
resource "aws_cloudwatch_event_rule" "tag_events" {
  name        = "${var.name}-cloudtrail-events"
  description = "CloudTrail management events for taggable resource creation"
  event_pattern = jsonencode({
    source      = ["aws.cloudtrail"]
    detail_type = ["AWS API Call via CloudTrail"]
    detail = {
      eventSource = ["ec2.amazonaws.com", "rds.amazonaws.com"]
      eventName = {
        anything_but = ["Delete*"]
      }
      readOnly = [false]
    }
  })
}

# Note: EventBridge pattern cannot match on nested requestParameters items;
# the Lambda filters eventName (RunInstances, CreateVolume, CreateDBInstance)
# and skips anything else. The pattern above narrows to the relevant services.

resource "aws_cloudwatch_event_target" "sqs" {
  rule      = aws_cloudwatch_event_rule.tag_events.name
  target_id = "SQS"
  arn       = aws_sqs_queue.main.arn
  input_transformer {
    input_paths = {
      account = "$.account"
      region  = "$.region"
      detail  = "$.detail"
    }
    input_template = <<-EOT
      {"source":"aws.cloudtrail","detail-type":"AWS API Call via CloudTrail","account":<account>,"region":<region>,"detail":<detail>}
    EOT
  }
}

# --- Lambda ---
resource "aws_iam_role" "lambda" {
  name = "${var.name}-lambda-role"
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
  name = "${var.name}-lambda-policy"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "CloudWatchLogs"
        Effect   = "Allow"
        Action   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "arn:aws:logs:${var.aws_region}:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/${var.name}:*"
      },
      {
        Sid      = "SQSConsume"
        Effect   = "Allow"
        Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
        Resource = [aws_sqs_queue.main.arn]
      },
      {
        Sid      = "EC2Tag"
        Effect   = "Allow"
        Action   = ["ec2:DescribeTags", "ec2:CreateTags"]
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
        Resource = var.allowlisted_role_arns
      }
    ]
  })
}

data "aws_caller_identity" "current" {}

resource "aws_lambda_function" "tagger" {
  function_name = var.name
  role          = aws_iam_role.lambda.arn
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = ["arm64"]
  filename      = var.lambda_zip_path
  timeout       = 60
  memory_size   = 512
  environment {
    variables = {
      DRY_RUN               = tostring(var.dry_run)
      MANAGED_BY            = var.managed_by
      ACCOUNT_ENV_MAP       = local.account_env_json
      ALLOWLISTED_ROLE_ARNS = join(",", var.allowlisted_role_arns)
      ROLE_ARNS             = local.role_arns_json
      AWS_ACCOUNT_ID        = data.aws_caller_identity.current.account_id
    }
  }
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagger.arn
  enabled                            = true
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = var.maximum_batching_window
  function_response_types            = ["ReportBatchItemFailures"]
}

# --- Alarms ---
resource "aws_cloudwatch_metric_alarm" "dlq_depth" {
  alarm_name          = "${var.name}-dlq-depth"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages in DLQ indicate repeated tag-processing failures"
  dimensions          = { QueueName = aws_sqs_queue.dlq.name }
  treat_missing_data  = "notBreaching"
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  dimensions          = { FunctionName = aws_lambda_function.tagger.function_name }
  treat_missing_data  = "notBreaching"
}

resource "aws_sns_topic" "alarms" {
  count = var.alarm_email != "" ? 1 : 0
  name  = "${var.name}-alarms"
}

resource "aws_sns_topic_subscription" "alarms" {
  count     = var.alarm_email != "" ? 1 : 0
  topic_arn = aws_sns_topic.alarms[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

output "queue_url" { value = aws_sqs_queue.main.id }
output "dlq_url" { value = aws_sqs_queue.dlq.id }
output "function_name" { value = aws_lambda_function.tagger.function_name }
