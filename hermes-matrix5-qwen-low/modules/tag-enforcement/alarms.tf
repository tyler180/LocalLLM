# ---------------------------------------------------------------------------
# Alarms: DLQ depth (poison messages), queue age of oldest message (pipeline
# stalled), Lambda errors and throttles, and event source mapping state.
# ---------------------------------------------------------------------------

locals {
  use_email   = var.alarm_sns_topic_arn == "" && var.alarm_email != ""
  alarm_topic = var.alarm_sns_topic_arn != "" ? var.alarm_sns_topic_arn : (local.use_email ? aws_sns_topic.alarms[0].arn : "")
}

resource "aws_sns_topic" "alarms" {
  count = local.use_email ? 1 : 0
  name  = "${var.name}-alarms"
  tags  = var.tags
}

resource "aws_sns_topic_subscription" "alarm_email" {
  count     = local.use_email ? 1 : 0
  topic_arn = aws_sns_topic.alarms[0].arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${var.name}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages reached maxReceiveCount and landed on the DLQ: inspect and redrive after fixing the root cause"
  alarm_actions       = local.alarm_topic == "" ? [] : [local.alarm_topic]
  ok_actions          = local.alarm_topic == "" ? [] : [local.alarm_topic]

  dimensions = {
    QueueName = aws_sqs_queue.dlq.name
  }
  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${var.name}-queue-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 2
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest message is older than 15 minutes: pipeline is stalled or failing repeatedly"
  alarm_actions       = local.alarm_topic == "" ? [] : [local.alarm_topic]

  dimensions = {
    QueueName = aws_sqs_queue.main.name
  }
  tags = var.tags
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
  alarm_description   = "Lambda invocation errors (beyond per-message partial failures)"
  alarm_actions       = local.alarm_topic == "" ? [] : [local.alarm_topic]

  dimensions = {
    FunctionName = var.lambda_function_name
  }
  tags = var.tags
}

resource "aws_cloudwatch_metric_alarm" "lambda_throttles" {
  alarm_name          = "${var.name}-lambda-throttles"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Throttles"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda invocations throttled: check reserved concurrency and account limits"
  alarm_actions       = local.alarm_topic == "" ? [] : [local.alarm_topic]

  dimensions = {
    FunctionName = var.lambda_function_name
  }
  tags = var.tags
}