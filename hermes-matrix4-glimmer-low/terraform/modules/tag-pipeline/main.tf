variable "name_prefix" { type = string }
variable "aws_region" { type = string }
variable "lambda_function_name" { type = string }
variable "lambda_zip_path" { type = string }
variable "event_patterns" {
  type = list(any)
  default = [
    {
      source      = ["aws.ec2"]
      detail_type = ["AWS API Call via CloudTrail"]
      detail      = { eventName = ["RunInstances", "CreateVolume"] }
    },
    {
      source      = ["aws.rds"]
      detail_type = ["AWS API Call via CloudTrail"]
      detail      = { eventName = ["CreateDBInstance"] }
    }
  ]
}
variable "account_environments" {
  type    = map(string)
  default = {}
}
variable "role_allowlist" {
  type    = map(string)
  default = {}
}
variable "dry_run" {
  type    = bool
  default = true
}
variable "alarm_email" {
  type    = string
  default = ""
}
variable "dlq_max_receive_count" {
  type    = number
  default = 5
}
variable "queue_visibility_timeout_seconds" {
  type    = number
  default = 120
}

locals {
  config_json = jsonencode({
    account_environments = var.account_environments
    role_allowlist       = var.role_allowlist
    dry_run              = var.dry_run
    managed_by           = "tag-compliance"
  })
}

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-tag-dlq"
  message_retention_seconds = 1209600
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name_prefix}-tag-events"
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.dlq_max_receive_count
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
  count = length(var.event_patterns)
  name  = "${var.name_prefix}-${var.event_patterns[count.index].source[0]}-api-calls"
  event_pattern = jsonencode({
    source      = var.event_patterns[count.index].source
    detail-type = var.event_patterns[count.index].detail_type
    detail      = var.event_patterns[count.index].detail
  })
}

resource "aws_cloudwatch_event_target" "to_sqs" {
  count     = length(var.event_patterns)
  rule      = aws_cloudwatch_event_rule.api_calls[count.index].name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
  # EventBridge -> SQS target input is the event itself; no input_transformer
  # needed because the Lambda parses detail directly.
}

resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-tag-lambda"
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
  name = "least-privilege"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
        Resource = aws_sqs_queue.main.arn
      },
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "arn:aws:logs:${var.aws_region}:*:log-group:/aws/lambda/${var.lambda_function_name}:*"
      },
      # Cross-account tagging only via sts:AssumeRole on allowlisted roles.
      {
        Effect   = "Allow"
        Action   = ["sts:AssumeRole"]
        Resource = values(var.role_allowlist)
      },
      # Same-account EC2/RDS tagging.
      {
        Effect   = "Allow"
        Action   = ["ec2:CreateTags", "ec2:DescribeTags", "rds:AddTagsToResource", "rds:ListTagsForResource", "rds:DescribeDBInstances"]
        Resource = "*"
      }
    ]
  })
}

resource "aws_lambda_function" "tagger" {
  function_name = var.lambda_function_name
  role          = aws_iam_role.lambda.arn
  handler       = "bootstrap"
  runtime       = "go1.x"
  filename      = var.lambda_zip_path
  timeout       = 60
  environment {
    variables = {
      DRY_RUN         = tostring(var.dry_run)
      TAG_CONFIG_JSON = local.config_json
    }
  }
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagger.arn
  batch_size                         = 10
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]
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
  treat_missing_data  = "notBreaching"
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  alarm_actions = var.alarm_email != "" ? [aws_sns_topic.alerts[0].arn] : []
}

resource "aws_sns_topic" "alerts" {
  count = var.alarm_email != "" ? 1 : 0
  name  = "${var.name_prefix}-alerts"
}
resource "aws_sns_topic_subscription" "email" {
  count     = var.alarm_email != "" ? 1 : 0
  topic_arn = aws_sns_topic.alerts[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

output "queue_url" { value = aws_sqs_queue.main.url }
output "dlq_url" { value = aws_sqs_queue.dlq.url }
output "lambda_arn" { value = aws_lambda_function.tagger.arn }
