# CloudTrail -> EventBridge -> SQS -> Lambda pipeline for tag compliance.
#
# One EventBridge rule matches exactly the three create APIs handled by
# the Lambda (EC2 RunInstances, EC2 CreateVolume, RDS CreateDBInstance).
# Everything else is filtered out before it reaches SQS.

locals {
  cross_account_role_arns = distinct(values(var.role_account_mappings))
}

resource "aws_cloudwatch_event_rule" "tag_events" {
  name_prefix = "${var.name_prefix}-"
  description = "CloudTrail create events for tag compliance: RunInstances, CreateVolume, CreateDBInstance"

  event_pattern = jsonencode([
    {
      source        = ["aws.ec2"]
      "detail-type" = ["AWS API Call via CloudTrail"]
      detail = {
        eventSource = ["ec2.amazonaws.com"]
        eventName   = ["RunInstances"]
      }
    },
    {
      source        = ["aws.ec2"]
      "detail-type" = ["AWS API Call via CloudTrail"]
      detail = {
        eventSource = ["ec2.amazonaws.com"]
        eventName   = ["CreateVolume"]
      }
    },
    {
      source        = ["aws.rds"]
      "detail-type" = ["AWS API Call via CloudTrail"]
      detail = {
        eventSource = ["rds.amazonaws.com"]
        eventName   = ["CreateDBInstance"]
      }
    }
  ])

  tags = var.tags
}

resource "aws_sqs_queue" "dead_letter" {
  name_prefix               = "${var.name_prefix}-dlq-"
  message_retention_seconds = 1209600 # 14 days: time to inspect and replay
  sqs_managed_sse_enabled   = true

  tags = var.tags
}

resource "aws_sqs_queue" "events" {
  name_prefix                = "${var.name_prefix}-"
  visibility_timeout_seconds = var.function_timeout_seconds * 6
  message_retention_seconds  = 1209600
  sqs_managed_sse_enabled    = true

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dead_letter.arn
    maxReceiveCount     = var.max_receive_count
  })

  tags = var.tags
}

# Only this EventBridge rule may send to the queue, and only from this
# account's event bus. Any other producer is denied by the queue policy.
resource "aws_sqs_queue_policy" "events" {
  queue_url = aws_sqs_queue.events.url

  policy = data.aws_iam_policy_document.queue_send.json
}

resource "aws_cloudwatch_event_target" "to_sqs" {
  rule      = aws_cloudwatch_event_rule.tag_events.name
  target_id = "sqs"
  arn       = aws_sqs_queue.events.arn
}

resource "aws_lambda_function" "tagger" {
  function_name = "${var.name_prefix}-tagger"
  description   = "Applies environment/managedby/createdby tags to newly created EC2, EBS and RDS resources."
  role          = aws_iam_role.lambda.arn
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = ["arm64"]
  filename      = var.lambda_package_path
  timeout       = var.function_timeout_seconds
  memory_size   = var.function_memory_mb

  environment {
    variables = {
      DRY_RUN                      = var.dry_run ? "true" : "false"
      MANAGED_BY                   = var.managed_by
      EXECUTION_ACCOUNT_ID         = var.execution_account_id
      ENVIRONMENT_ACCOUNT_MAPPINGS = jsonencode(var.environment_account_mappings)
      ROLE_ACCOUNT_MAPPINGS        = jsonencode(var.role_account_mappings)
    }
  }

  tags = var.tags

  depends_on = [aws_iam_role_policy.lambda]
}

# Partial batch failure reporting: the Lambda returns the MessageIds it
# could not process; only those messages are retried (and eventually
# redriven to the DLQ), successful records in the same batch are deleted.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.events.arn
  function_name                      = aws_lambda_function.tagger.arn
  enabled                            = true
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]
}

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${var.name_prefix}-dlq-not-empty"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Tag compliance messages are reaching the DLQ. Inspect, fix, and replay from the DLQ."
  treat_missing_data  = "notBreaching"

  dimensions = {
    QueueName = aws_sqs_queue.dead_letter.name
  }

  alarm_actions = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
  ok_actions    = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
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
  alarm_description   = "Tag compliance Lambda is erroring. Check CloudWatch Logs before replaying the DLQ."
  treat_missing_data  = "notBreaching"

  dimensions = {
    FunctionName = aws_lambda_function.tagger.function_name
  }

  alarm_actions = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
  ok_actions    = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}

resource "aws_cloudwatch_metric_alarm" "sqs_oldest_age" {
  alarm_name          = "${var.name_prefix}-sqs-oldest-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Messages are ageing in the tag compliance queue; the Lambda may be falling behind or erroring."
  treat_missing_data  = "notBreaching"

  dimensions = {
    QueueName = aws_sqs_queue.events.name
  }

  alarm_actions = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
  ok_actions    = var.alarm_sns_topic_arn != "" ? [var.alarm_sns_topic_arn] : []
}
