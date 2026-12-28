terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
    archive = {
      source  = "hashicorp/archive"
      version = ">= 2.0"
    }
  }
}

variable "name_prefix" { type = string }
variable "lambda_zip_path" { type = string }
variable "lambda_environment" {
  type = map(string)
  default = {
    DRY_RUN = "true"
  }
}
variable "account_environments_json" { type = string }
variable "cross_account_roles_json" { type = string }
variable "batch_size" {
  type    = number
  default = 10
}
variable "max_receive_count" {
  type    = number
  default = 3
}
variable "alarm_email" {
  type    = string
  default = ""
}
variable "cross_account_role_name" {
  type    = string
  default = "TagCompliance"
}
variable "central_account_id" { type = string }
variable "external_id" {
  type    = string
  default = "tag-compliance"
}

locals {
  name = var.name_prefix
}

# DLQ first so main queue can reference it.
resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = 1209600
}

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-queue"
  visibility_timeout_seconds = 300
  message_retention_seconds  = 1209600
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AllowEventBridgeSend"
      Effect    = "Allow"
      Principal = { Service = "events.amazonaws.com" }
      Action    = ["sqs:SendMessage"]
      Resource  = aws_sqs_queue.main.arn
    }]
  })
}

resource "aws_cloudwatch_event_rule" "api_calls" {
  name        = "${local.name}-api-calls"
  description = "CloudTrail API events for tag compliance"
  event_pattern = jsonencode({
    source        = ["aws.ec2", "aws.rds"]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
}

resource "aws_cloudwatch_event_target" "to_sqs" {
  rule      = aws_cloudwatch_event_rule.api_calls.name
  target_id = "SQS"
  arn       = aws_sqs_queue.main.arn
  # No input transformer: the full EventBridge event is delivered to SQS
  # and the Lambda parses its `detail` field.
}
