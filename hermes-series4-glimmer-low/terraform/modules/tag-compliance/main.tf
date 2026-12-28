data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

locals {
  env_csv  = join(",", [for k, v in var.account_environments : "${k}:${v}"])
  role_csv = join(",", [for k, v in var.allowed_roles : "${k}:${v}"])
}

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name}-dlq"
  message_retention_seconds = 1209600
}

resource "aws_sqs_queue" "main" {
  name                       = var.name
  visibility_timeout_seconds = var.lambda_timeout * 6
  message_retention_seconds  = 345600
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
  sqs_managed_sse_enabled = true
}

# EventBridge: CloudTrail API events for the three create operations only.
resource "aws_cloudwatch_event_rule" "creates" {
  name        = "${var.name}-creates"
  description = "CloudTrail RunInstances/CreateVolume/CreateDBInstance"
  event_pattern = jsonencode({
    "detail-type" = ["AWS API Call via CloudTrail"]
    source = [
      { "source" = "aws.ec2", "detail" = { "eventName" = ["RunInstances", "CreateVolume"] } },
      { "source" = "aws.rds", "detail" = { "eventName" = ["CreateDBInstance"] } },
    ]
    detail = { "errorCode" = [{ "exists" = false }] }
  })
  # Note: the `account` key above is set only when source_accounts is
  # non-empty; if null is encoded, remove it in a provider-validated
  # revision. Pattern is intentionally source/eventName filtered so
  # non-create API calls never reach SQS.
}

resource "aws_cloudwatch_event_target" "to_sqs" {
  rule      = aws_cloudwatch_event_rule.creates.name
  target_id = "sqs"
  arn       = aws_sqs_queue.main.arn
  # EventBridge passes the full event as the SQS message body.
}

resource "aws_lambda_function" "tagger" {
  function_name = "${var.name}-tagger"
  handler       = "bootstrap"
  runtime       = "go1.x"
  role          = aws_iam_role.lambda.arn
  filename      = var.lambda_zip_path
  timeout       = var.lambda_timeout
  memory_size   = 256

  environment {
    variables = {
      ACCOUNT_ENVIRONMENTS = local.env_csv
      ALLOWED_ROLES        = local.role_csv
      MANAGED_BY           = var.managed_by
      DRY_RUN              = tostring(var.dry_run)
    }
  }
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tagger.arn
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]
}

resource "aws_cloudwatch_metric_alarm" "dlq_depth" {
  alarm_name          = "${var.name}-dlq-depth"
  comparison_operator = "GreaterThanThreshold"
  threshold           = 0
  evaluation_periods  = 1
  period              = 60
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  dimensions          = { QueueName = aws_sqs_queue.dlq.name }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${var.name}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  threshold           = 0
  evaluation_periods  = 1
  period              = 60
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  dimensions          = { FunctionName = aws_lambda_function.tagger.function_name }
}

resource "aws_cloudwatch_metric_alarm" "sqs_age" {
  alarm_name          = "${var.name}-sqs-age"
  comparison_operator = "GreaterThanThreshold"
  threshold           = 300
  evaluation_periods  = 2
  period              = 60
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  dimensions          = { QueueName = aws_sqs_queue.main.name }
}
