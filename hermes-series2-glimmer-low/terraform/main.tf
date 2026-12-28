# Hub account: EventBridge rule (fed by CloudTrail in each source account via
# a CloudTrail event data store / event bus federation is out of scope) ->
# SQS -> Lambda. Source accounts send via their own EventBridge -> SQS bridge;
# here the hub queue is the single consumer queue.

locals {
  # JSON config handed to the Lambda as TAG_CONFIG_JSON.
  lambda_config = jsonencode({
    account_environments = var.account_environments
    role_arns            = var.account_roles
    managed_by           = var.managed_by
    dry_run              = var.dry_run
    max_concurrency      = 5
    max_retries          = 3
  })

  # One rule per (source, eventName) pair: EventBridge patterns cannot pair
  # source and eventName in a single pattern, so a single rule would
  # over-match (e.g. rds RunInstances) and poison the queue.
  event_specs = [
    { key = "ec2-RunInstances", source = "ec2.amazonaws.com", event_name = "RunInstances" },
    { key = "ec2-CreateVolume", source = "ec2.amazonaws.com", event_name = "CreateVolume" },
    { key = "rds-CreateDBInstance", source = "rds.amazonaws.com", event_name = "CreateDBInstance" },
  ]
}

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = 1209600
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name_prefix}-queue"
  visibility_timeout_seconds = var.function_timeout * 6
  message_retention_seconds  = 345600
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
}

# Only EventBridge (and the DLQ redrive path) may send to the queue.
resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "AllowEventBridgeSend"
        Effect = "Allow"
        Principal = {
          Service = "events.amazonaws.com"
        }
        Action   = "sqs:SendMessage"
        Resource = aws_sqs_queue.main.arn
      },
      {
        Sid       = "AllowOwnerSend"
        Effect    = "Allow"
        Principal = { AWS = "arn:aws:iam::${var.hub_account_id}:root" }
        Action    = "sqs:SendMessage"
        Resource  = aws_sqs_queue.main.arn
      }
    ]
  })
}

# EventBridge: only the three handled CloudTrail API events. Error calls are
# excluded implicitly: successful calls populate responseElements, and the
# Lambda treats any other shape as a per-message failure (redrive/DLQ).
resource "aws_cloudwatch_event_rule" "api_events" {
  for_each = { for spec in local.event_specs : spec.key => spec }
  name     = "${var.name_prefix}-${each.value.key}"
  event_pattern = jsonencode({
    source        = [each.value.source]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = [each.value.event_name]
    }
  })
}

resource "aws_cloudwatch_event_target" "queue" {
  for_each  = aws_cloudwatch_event_rule.api_events
  rule      = each.value.name
  target_id = "SQS"
  arn       = aws_sqs_queue.main.arn
}

resource "aws_lambda_function" "tagger" {
  function_name = "${var.name_prefix}-lambda"
  role          = aws_iam_role.lambda.arn
  runtime       = "go1.x"
  handler       = "bootstrap"
  filename      = var.lambda_zip_path
  timeout       = var.function_timeout
  environment {
    variables = {
      TAG_CONFIG_JSON = local.lambda_config
      DRY_RUN         = tostring(var.dry_run)
    }
  }
}

# Partial-failure reporting: failed records are returned via
# BatchItemFailures and stay on the queue for redrive, instead of being
# deleted after a whole-batch failure.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagger.arn
  enabled                            = true
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]
}

resource "aws_cloudwatch_metric_alarm" "dlq_depth" {
  alarm_name          = "${var.name_prefix}-dlq-depth"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages in the tag-compliance DLQ"
  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  alarm_actions = var.alarm_email != "" ? [aws_sns_topic.alerts[0].arn] : []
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
  alarm_description   = "Tag-compliance Lambda errors"
  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }
  alarm_actions = var.alarm_email != "" ? [aws_sns_topic.alerts[0].arn] : []
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${var.name_prefix}-queue-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 300
  alarm_description   = "Oldest message in the tag-compliance queue is aging"
  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
  alarm_actions = var.alarm_email != "" ? [aws_sns_topic.alerts[0].arn] : []
}

resource "aws_sns_topic" "alerts" {
  count = var.alarm_email != "" ? 1 : 0
  name  = "${var.name_prefix}-alerts"
}

resource "aws_sns_topic_subscription" "alerts" {
  count     = var.alarm_email != "" ? 1 : 0
  topic_arn = aws_sns_topic.alerts[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

output "queue_url" {
  value = aws_sqs_queue.main.url
}

output "dlq_url" {
  value = aws_sqs_queue.dlq.url
}

output "lambda_function_name" {
  value = aws_lambda_function.tagger.function_name
}

output "event_rule_names" {
  value = [for r in aws_cloudwatch_event_rule.api_events : r.name]
}
