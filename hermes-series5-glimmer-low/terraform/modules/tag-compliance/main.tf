resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = 1209600 # 14 days
}

resource "aws_sqs_queue" "main" {
  name                       = var.name_prefix
  visibility_timeout_seconds = 120 # >= 6x Lambda timeout (20s)
  message_retention_seconds  = 86400
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
}

# Only the EventBridge rule for this module may send to the queue.
resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Sid       = "AllowEventBridgeRule"
      Effect    = "Allow"
      Principal = { Service = "events.amazonaws.com" }
      Action    = "sqs:SendMessage"
      Resource  = aws_sqs_queue.main.arn
      Condition = {
        ArnEquals = { "aws:SourceArn" = aws_cloudwatch_event_rule.cloudtrail.arn }
      }
    }]
  })
}

# CloudTrail API events (EventBridge source, detail-type "AWS API Call via
# CloudTrail") filtered to the three creation events. EventBridge delivers
# to SQS; CloudTrail must be enabled with EventBridge logging in each
# source account/region (see README).
resource "aws_cloudwatch_event_rule" "cloudtrail" {
  name        = "${var.name_prefix}-cloudtrail"
  description = "CloudTrail API creation events for tag compliance"
  event_pattern = jsonencode({
    "detail-type" = ["AWS API Call via CloudTrail"]
    source        = var.event_pattern.sources
    detail = {
      eventName = var.event_pattern.event_names
    }
  })
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule      = aws_cloudwatch_event_rule.cloudtrail.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
}

data "aws_caller_identity" "current" {}

locals {
  account_env_json = jsonencode(var.account_environments)
  roles_json       = jsonencode(var.roles)
}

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
}

# Least privilege: receive/delete from this queue only, logs, and
# sts:AssumeRole restricted to the explicitly allowlisted role ARNs.
resource "aws_iam_policy" "lambda" {
  name = "${var.name_prefix}-lambda"
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = [
          "logs:CreateLogGroup",
          "logs:CreateLogStream",
          "logs:PutLogEvents"
        ]
        Resource = "arn:aws:logs:${data.aws_region.current.name}:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/${var.name_prefix}:*"
      },
      {
        Effect = "Allow"
        Action = [
          "sqs:ReceiveMessage",
          "sqs:DeleteMessage",
          "sqs:GetQueueAttributes"
        ]
        Resource = aws_sqs_queue.main.arn
      },
      {
        Effect   = "Allow"
        Action   = ["sts:AssumeRole"]
        Resource = distinct(values(var.roles))
      }
    ]
  })
}

data "aws_region" "current" {}

resource "aws_iam_role_policy_attachment" "lambda" {
  role       = aws_iam_role.lambda.name
  policy_arn = aws_iam_policy.lambda.arn
}

resource "aws_lambda_function" "tagger" {
  function_name = var.name_prefix
  role          = aws_iam_role.lambda.arn
  handler       = "bootstrap"
  runtime       = "go1.x"
  filename      = var.lambda_zip_path
  timeout       = 20
  memory_size   = 256

  environment {
    variables = {
      ACCOUNT_ENVIRONMENTS_JSON = local.account_env_json
      ROLES_JSON                = local.roles_json
      MANAGED_BY                = var.managed_by
      DRY_RUN                   = tostring(var.dry_run)
    }
  }
}

# Partial failure reporting: the handler returns batchItemFailures and
# only failed messages are retried / redriven.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagger.arn
  enabled                            = true
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]
}

resource "aws_cloudwatch_metric_alarm" "dlq" {
  alarm_name          = "${var.name_prefix}-dlq-messages"
  comparison_operator = "GreaterThanOrEqualToThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 1
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  alarm_description = "Tag compliance DLQ received messages; inspect and redrive (see README)."
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name_prefix}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
}

resource "aws_sns_topic" "alarms" {
  count = var.alarm_email == "" ? 0 : 1
  name  = "${var.name_prefix}-alarms"
}

resource "aws_sns_topic_subscription" "email" {
  count     = var.alarm_email == "" ? 0 : 1
  topic_arn = aws_sns_topic.alarms[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.tagger.function_name
}

output "event_rule_name" {
  value = aws_cloudwatch_event_rule.cloudtrail.name
}
