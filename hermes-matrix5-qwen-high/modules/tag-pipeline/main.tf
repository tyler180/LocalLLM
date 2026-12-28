terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

# ---------------------------------------------------------------------------
# Locals
# ---------------------------------------------------------------------------

data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

locals {
  hub_account_id = var.hub_account_id != "" ? var.hub_account_id : data.aws_caller_identity.current.account_id
  name           = "${var.project}-${var.environment}"

  # Explicit role list wins; otherwise derived from the member_roles map.
  member_role_arns = distinct(concat(
    var.member_role_arns,
    values(var.member_roles),
  ))

  # EventBridge rule: only management events for the three API calls the
  # pipeline understands, from EC2 and RDS. Everything else is filtered out
  # before it ever reaches SQS.
  event_pattern = jsonencode({
    source      = ["aws.ec2", "aws.rds"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })

  # Least-privilege execution policy. The AssumeRole statement only exists
  # when at least one member role is allowlisted; when the list is empty the
  # pipeline can only tag resources in the hub account.
  lambda_policy = jsonencode({
    Version = "2012-10-17"
    Statement = concat(
      [
        {
          Sid    = "ConsumeQueue"
          Effect = "Allow"
          Action = [
            "sqs:ReceiveMessage",
            "sqs:DeleteMessage",
            "sqs:GetQueueAttributes",
            "sqs:GetQueueUrl",
            "sqs:ChangeMessageVisibility",
          ]
          Resource = [aws_sqs_queue.main.arn]
        },
        {
          # EC2/RDS tag actions cannot be meaningfully resource-scoped
          # (tag propagation touches ARNs not known up front), so these
          # stay account-wide but are write/read-only tag operations.
          Sid    = "TagHubResources"
          Effect = "Allow"
          Action = [
            "ec2:CreateTags",
            "ec2:DescribeTags",
            "ec2:DescribeInstances",
            "ec2:DescribeVolumes",
            "rds:AddTagsToResource",
            "rds:DescribeDBInstances",
          ]
          Resource = ["*"]
        },
        {
          Sid      = "Logs"
          Effect   = "Allow"
          Action   = ["logs:CreateLogStream", "logs:PutLogEvents"]
          Resource = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
        },
      ],
      length(local.member_role_arns) > 0 ? [
        {
          Sid      = "AssumeMemberRoles"
          Effect   = "Allow"
          Action   = ["sts:AssumeRole"]
          Resource = local.member_role_arns
        }
      ] : [],
    )
  })
}

# ---------------------------------------------------------------------------
# SQS: main queue + DLQ with redrive
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dead_letter" {
  name                      = "${local.name}-tag-events-dlq"
  message_retention_seconds = var.dlq_retention_seconds

  tags = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-tag-events"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = var.queue_retention_seconds
  receive_wait_time_seconds  = 10 # long poll: fewer empty receives, cheaper

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dead_letter.arn
    maxReceiveCount     = var.max_receive_count
  })

  tags = var.tags
}

# Resource policy: only this EventBridge rule may enqueue. Scoped by
# aws:SourceArn so no other rule/bus in the account can inject messages.
data "aws_iam_policy_document" "queue" {
  statement {
    sid       = "AllowEventBridgeEnqueue"
    effect    = "Allow"
    actions   = ["sqs:SendMessage"]
    resources = [aws_sqs_queue.main.arn]

    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }

    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.cloudtrail_api_calls.arn]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue.json
}

# ---------------------------------------------------------------------------
# EventBridge rule (CloudTrail management events -> SQS)
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "cloudtrail_api_calls" {
  name          = "${local.name}-tag-events"
  description   = "Route EC2/RDS creation API calls to the tag compliance pipeline"
  event_pattern = local.event_pattern
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule = aws_cloudwatch_event_rule.cloudtrail_api_calls.name
  arn  = aws_sqs_queue.main.arn
}

# ---------------------------------------------------------------------------
# Lambda: execution role (least privilege)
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
  name               = "${local.name}-tag-compliance"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${local.name}-tag-compliance"
  role   = aws_iam_role.lambda.id
  policy = local.lambda_policy
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}-tag-compliance"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

# ---------------------------------------------------------------------------
# Lambda function + event source mapping (partial batch failures)
# ---------------------------------------------------------------------------

resource "aws_lambda_function" "tag_compliance" {
  function_name    = "${local.name}-tag-compliance"
  description      = "Enforces required tags on EC2/EBS/RDS resources created via CloudTrail-observed API calls"
  role             = aws_iam_role.lambda.arn
  runtime          = "provided.al2023"
  handler          = "main"
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  timeout          = var.lambda_timeout_seconds
  memory_size      = var.lambda_memory_mb

  # Bounds concurrent invocations (and therefore in-flight tagging calls).
  reserved_concurrent_executions = var.maximum_concurrency

  environment {
    variables = {
      TAG_HUB_ACCOUNT_ID        = local.hub_account_id
      TAG_ACCOUNT_ENV_MAP       = jsonencode(var.account_env_map)
      TAG_MEMBER_ROLES          = jsonencode(var.member_roles)
      TAG_MANAGEDBY_VALUE       = var.managedby
      TAG_DRY_RUN               = var.dry_run ? "true" : "false"
      TAG_MAX_CONCURRENCY       = tostring(var.max_concurrency)
      TAG_MAX_RETRIES           = tostring(var.max_retries)
      TAG_DEDUP_TTL_SECONDS     = tostring(var.dedup_ttl_seconds)
      TAG_RETRY_BASE_BACKOFF_MS = tostring(var.retry_base_backoff_ms)
    }
  }

  tags = var.tags

  depends_on = [aws_cloudwatch_log_group.lambda]
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn        = aws_sqs_queue.main.arn
  function_name           = aws_lambda_function.tag_compliance.arn
  batch_size              = var.batch_size
  function_response_types = ["ReportBatchItemFailures"]
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

locals {
  alarm_actions = var.alarm_topic_arn != null ? [var.alarm_topic_arn] : []
}

resource "aws_cloudwatch_metric_alarm" "dlq_not_empty" {
  alarm_name          = "${local.name}-dlq-messages"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "ApproximateNumberOfMessagesVisible"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Messages reached the DLQ: redrive investigation required (see README)"
  alarm_actions       = local.alarm_actions
  ok_actions          = local.alarm_actions

  dimensions = { QueueName = aws_sqs_queue.dead_letter.name }
}

resource "aws_cloudwatch_metric_alarm" "lambda_errors" {
  alarm_name          = "${local.name}-lambda-errors"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 1
  metric_name         = "Errors"
  namespace           = "AWS/Lambda"
  period              = 300
  statistic           = "Sum"
  threshold           = 0
  alarm_description   = "Lambda reported errors beyond in-function retries"
  alarm_actions       = local.alarm_actions

  dimensions = { FunctionName = aws_lambda_function.tag_compliance.function_name }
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
  alarm_description   = "Lambda invocations throttled; check reserved concurrency and account limits"
  alarm_actions       = local.alarm_actions

  dimensions = { FunctionName = aws_lambda_function.tag_compliance.function_name }
}

resource "aws_cloudwatch_metric_alarm" "iterator_age" {
  alarm_name          = "${local.name}-iterator-age"
  comparison_operator = "GreaterThanThreshold"
  evaluation_periods  = 3
  metric_name         = "ApproximateAgeOfOldestMessage"
  namespace           = "AWS/SQS"
  period              = 300
  statistic           = "Maximum"
  threshold           = var.iterator_age_alarm_seconds
  alarm_description   = "Queue backlog older than threshold; pipeline is not keeping up"
  alarm_actions       = local.alarm_actions

  dimensions = { QueueName = aws_sqs_queue.main.name }
}