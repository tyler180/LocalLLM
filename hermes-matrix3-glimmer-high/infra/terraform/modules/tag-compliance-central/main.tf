locals {
  function_name = "${var.name_prefix}-lambda"
  queue_name    = "${var.name_prefix}-events"
  dlq_name      = "${var.name_prefix}-events-dlq"
}

# --- Dead-letter queue -------------------------------------------------
resource "aws_sqs_queue" "dlq" {
  name                       = local.dlq_name
  message_retention_seconds  = var.dlq_retention_seconds
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  sqs_managed_sse_enabled    = true
}

# --- Main queue, with redrive to the DLQ -------------------------------
resource "aws_sqs_queue" "main" {
  name                       = local.queue_name
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  message_retention_seconds  = var.message_retention_seconds
  sqs_managed_sse_enabled    = true

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
}

# Only EventBridge from the listed source accounts may send to this
# queue. The handler-side queue policy is the cross-account guardrail;
# the source modules add their own EventBridge role for the target.
resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.url
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid       = "AllowEventBridgeFromSourceAccounts"
        Effect    = "Allow"
        Principal = { Service = "eventbridge.amazonaws.com" }
        Action    = "sqs:SendMessage"
        Resource  = aws_sqs_queue.main.arn
        Condition = {
          StringEquals = {
            "aws:SourceAccount" = var.source_account_ids
          }
        }
      }
    ]
  })
}

# --- Lambda ------------------------------------------------------------
resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.function_name}"
  retention_in_days = var.log_retention_days
}

resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-lambda-role"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

# Least privilege: read/delete from the main queue only, write logs,
# and AssumeRole only on the allowlisted source roles. No direct
# ec2/rds permissions on the Lambda role -- tagging is done with the
# assumed source-account role.
resource "aws_iam_role_policy" "lambda_sqs" {
  name = "${var.name_prefix}-lambda-sqs"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = [
        "sqs:ReceiveMessage",
        "sqs:DeleteMessage",
        "sqs:GetQueueAttributes",
        "sqs:ChangeMessageVisibility",
      ]
      Resource = aws_sqs_queue.main.arn
    }]
  })
}

resource "aws_iam_role_policy" "lambda_assume_roles" {
  name = "${var.name_prefix}-lambda-assume-roles"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect   = "Allow"
      Action   = "sts:AssumeRole"
      Resource = values(var.role_arns)
    }]
  })
}

resource "aws_iam_role_policy" "lambda_logs" {
  name = "${var.name_prefix}-lambda-logs"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = [
        "logs:CreateLogGroup",
        "logs:CreateLogStream",
        "logs:PutLogEvents",
      ]
      Resource = "${aws_cloudwatch_log_group.lambda.arn}:*"
    }]
  })
}

resource "aws_lambda_function" "tag_compliance" {
  function_name = local.function_name
  filename      = var.lambda_zip_path
  handler       = "bootstrap"
  runtime       = "provided.al2023"
  architectures = ["arm64"]
  role          = aws_iam_role.lambda.arn
  timeout       = var.lambda_timeout_seconds
  memory_size   = var.lambda_memory_mb
  # source_code_hash only exists once a zip is built; during
  # `terraform validate` (no plan) the file is not read.
  source_code_hash = filebase64sha256(var.lambda_zip_path)

  environment {
    variables = {
      DRY_RUN                   = var.dry_run ? "true" : "false"
      MANAGED_BY                = var.managed_by
      ACCOUNT_ENVIRONMENTS_JSON = jsonencode(var.environment_account_map)
      ROLE_ARNS_JSON            = jsonencode(var.role_arns)
      MAX_CONCURRENT            = "5"
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]
}

# Partial batch failure reporting: only items listed in the response
# are retried; the rest are deleted from the queue.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tag_compliance.arn
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = var.maximum_batching_window_seconds
  function_response_types            = ["ReportBatchItemFailures"]

  scaling_config {
    maximum_concurrency = 5
  }
}
