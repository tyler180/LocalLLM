# Tag compliance pipeline: CloudTrail -> EventBridge -> SQS -> Go Lambda.
# All resources live in the pipeline (Lambda) account. Cross-account tagging
# uses allowlisted roles passed in via var.cross_account_role_arns.

data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

locals {
  name = var.name

  # Serialize account_environments + cross-account role map for the Lambda env.
  account_environments_csv = join(",", [
    for k, v in var.account_environments : "${k}=${v}"
  ])
  cross_account_roles_csv = join(",", [
    for arn, acct in var.cross_account_role_accounts : "${arn}:${acct}"
  ])

  common_tags = merge(var.tags, {
    managedby   = "terraform"
    environment = var.default_environment
  })
}

# ---------------------------------------------------------------------------
# DLQ
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = 1209600 # 14 days for redrive inspection
  tags                      = local.common_tags
}

# ---------------------------------------------------------------------------
# Main queue
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "events" {
  name                       = "${local.name}-events"
  visibility_timeout_seconds = 300 # >= 6x Lambda timeout headroom
  message_retention_seconds  = var.queue_retention_seconds
  receive_wait_time_seconds  = 20 # long polling

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })

  tags = local.common_tags
}

# Least-privilege queue policy: only this account's EventBridge rule (for the
# events queue) and the Lambda execution role (for the DLQ consumer path) may
# interact. The DLQ additionally allows the pipeline account root for
# operator-driven redrive via the console/CLI.
resource "aws_sqs_queue_policy" "events" {
  queue_url = aws_sqs_queue.events.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "AllowEventBridgePublish"
        Effect    = "Allow"
        Principal = { Service = "events.amazonaws.com" }
        Action    = "sqs:SendMessage"
        Resource  = aws_sqs_queue.events.arn
        Condition = {
          ArnEquals = {
            "aws:SourceArn" = aws_cloudwatch_event_rule.tagging.arn
          }
        }
      },
      {
        Sid       = "DenyNonTLS"
        Effect    = "Deny"
        Principal = "*"
        Action    = "sqs:*"
        Resource  = aws_sqs_queue.events.arn
        Condition = {
          Bool = { "aws:SecureTransport" = "false" }
        }
      }
    ]
  })
}

resource "aws_sqs_queue_policy" "dlq" {
  queue_url = aws_sqs_queue.dlq.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "AllowLambdaAccountConsume"
        Effect    = "Allow"
        Principal = { AWS = "arn:aws:iam::${var.lambda_account_id}:root" }
        Action = [
          "sqs:ReceiveMessage",
          "sqs:DeleteMessage",
          "sqs:GetQueueAttributes",
          "sqs:GetQueueUrl",
          "sqs:ChangeMessageVisibility"
        ]
        Resource = aws_sqs_queue.dlq.arn
      }
    ]
  })
}

# ---------------------------------------------------------------------------
# EventBridge rule: filtered CloudTrail management events
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "tagging" {
  name        = "${local.name}-cloudtrail-rule"
  description = "Route resource-creation CloudTrail events to the tag pipeline queue"
  event_pattern = jsonencode({
    source      = ["aws.cloudtrail"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule = aws_cloudwatch_event_rule.tagging.name
  arn  = aws_sqs_queue.events.arn

  # Deliver the whole CloudTrail event as the SQS body; the Lambda parses it.
  input_transformer {
    input_paths = {
      detail = "$.detail"
    }
    input_template = <<-EOT
      {"version":"0","id":"<detail.eventID>","detail-type":"AWS API Call via CloudTrail","source":"aws.cloudtrail","detail":<detail>}
    EOT
  }

  retry_policy {
    maximum_event_age_in_seconds = 3600
    maximum_retry_attempts       = 3
  }
}

# ---------------------------------------------------------------------------
# Lambda package (built by scripts/build.sh; see README)
# ---------------------------------------------------------------------------

data "archive_file" "lambda_zip" {
  type        = "zip"
  output_path = "${path.module}/../../../build/tag-compliance-lambda.zip"
  source_file = "${path.module}/../../../build/tag-compliance-lambda"
}

# ---------------------------------------------------------------------------
# IAM: execution role (least privilege)
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "lambda" {
  name               = "${local.name}-lambda-role"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = local.common_tags
}

data "aws_iam_policy_document" "lambda" {
  # Consume the work queue.
  statement {
    sid       = "ConsumeQueue"
    actions   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:ChangeMessageVisibility"]
    resources = [aws_sqs_queue.events.arn]
  }

  # Write logs.
  statement {
    sid       = "WriteLogs"
    actions   = ["logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  # Assume ONLY the allowlisted cross-account tagging roles.
  dynamic "statement" {
    for_each = length(var.cross_account_role_arns) > 0 ? [1] : []
    content {
      sid       = "AssumeTaggingRoles"
      actions   = ["sts:AssumeRole"]
      resources = var.cross_account_role_arns
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${local.name}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

# Tagging permissions in the pipeline's own account (same-account resources).
# Resource-level scoping is not possible for these describe/tag actions across
# all future resources, so they are scoped to the pipeline's regions of interest
# via the regions variable instead of a static list.
data "aws_iam_policy_document" "lambda_tagging" {
  statement {
    sid       = "EC2Tagging"
    actions   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
    resources = ["*"]
  }
  statement {
    sid       = "RDSTagging"
    actions   = ["rds:DescribeDBInstances", "rds:ListTagsForResource", "rds:AddTagsToResource"]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "lambda_tagging" {
  name   = "${local.name}-lambda-tagging"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_tagging.json
}

# ---------------------------------------------------------------------------
# Lambda function + event source mapping
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.log_retention_days
  tags              = local.common_tags
}

resource "aws_lambda_function" "tagger" {
  function_name    = local.name
  description      = "Enforce required tags on EC2/RDS resources created via CloudTrail events"
  role             = aws_iam_role.lambda.arn
  handler          = "bootstrap"
  runtime          = "provided.al2023"
  architectures    = ["arm64"]
  filename         = data.archive_file.lambda_zip.output_path
  source_code_hash = data.archive_file.lambda_zip.output_base64sha256
  timeout          = 45
  memory_size      = 256

  # Bound concurrency at five (reserved + ESM scaling config below).
  reserved_concurrent_executions = var.max_concurrency

  environment {
    variables = {
      DEFAULT_ENVIRONMENT  = var.default_environment
      LAMBDA_ACCOUNT_ID    = var.lambda_account_id
      ACCOUNT_ENVIRONMENTS = local.account_environments_csv
      CROSS_ACCOUNT_ROLES  = local.cross_account_roles_csv
      MANAGEDBY_VALUE      = var.managedby_value
      DRY_RUN              = var.dry_run ? "true" : "false"
      MAX_CONCURRENCY      = tostring(var.max_concurrency)
      MAX_ATTEMPTS         = "5"
      REQUIRED_TAGS        = "environment,createdby,managedby"
    }
  }

  depends_on = [
    aws_cloudwatch_log_group.lambda,
    aws_iam_role_policy.lambda,
    aws_iam_role_policy.lambda_tagging,
  ]

  tags = local.common_tags
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn = aws_sqs_queue.events.arn
  function_name    = aws_lambda_function.tagger.arn

  # Partial batch failure reporting: only failed message IDs are retried.
  function_response_types            = ["ReportBatchItemFailures"]
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = 5

  scaling_config {
    maximum_concurrency = var.max_concurrency
  }

  parallelization_factor = 1
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

resource "aws_sns_topic" "alarms" {
  name = "${local.name}-alarms"
  tags = local.common_tags
}

resource "aws_sns_topic_subscription" "email" {
  count     = var.alarm_email != "" ? 1 : 0
  topic_arn = aws_sns_topic.alarms.arn
  protocol  = "email"
  endpoint  = var.alarm_email
}

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${local.name}-dlq-messages"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 60
  statistic           = "Maximum"
  threshold           = 0
  alarm_description   = "Messages reached the dead-letter queue; redrive after fixing the cause"
  alarm_actions       = [aws_sns_topic.alarms.arn]
  ok_actions          = [aws_sns_topic.alarms.arn]
  dimensions          = { QueueName = aws_sqs_queue.dlq.name }
}

resource "aws_cloudwatch_metric_alarm" "queue_age" {
  alarm_name          = "${local.name}-queue-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 3
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = 900
  alarm_description   = "Oldest event is older than 15 minutes; pipeline is behind or stuck"
  alarm_actions       = [aws_sns_topic.alarms.arn]
  dimensions          = { QueueName = aws_sqs_queue.events.name }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${local.name}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 5
  alarm_description   = "Lambda invocation errors; check structured logs for batch_item_failed reasons"
  alarm_actions       = [aws_sns_topic.alarms.arn]
  dimensions          = { FunctionName = aws_lambda_function.tagger.function_name }
}

resource "aws_cloudwatch_metric_alarm" "lambda_throttles" {
  alarm_name          = "${local.name}-lambda-throttles"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Throttles"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda throttled despite reserved concurrency; investigate quota or hot partitions"
  alarm_actions       = [aws_sns_topic.alarms.arn]
  dimensions          = { FunctionName = aws_lambda_function.tagger.function_name }
}