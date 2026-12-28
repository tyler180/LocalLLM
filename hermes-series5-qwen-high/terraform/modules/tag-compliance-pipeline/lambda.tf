# ---------------------------------------------------------------------------
# Lambda function, log group, and SQS event source mapping
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "pipeline" {
  function_name    = local.name
  description      = "Enforces tagging policy on CloudTrail-reported resource creations"
  role             = aws_iam_role.lambda.arn
  filename         = var.lambda_zip_path
  source_code_hash = filebase64sha256(var.lambda_zip_path)
  architectures    = [var.lambda_architecture]
  timeout          = var.lambda_timeout_seconds
  memory_size      = var.lambda_memory_mb
  handler          = "bootstrap"
  runtime          = "provided.al2023"

  # Hard cap on parallel executions; mirrors the in-process worker pool.
  reserved_concurrent_executions = var.reserved_concurrency

  environment {
    variables = {
      TAG_COMPLIANCE_CONFIG = local.pipeline_config
    }
  }

  depends_on = [
    aws_cloudwatch_log_group.lambda,
  ]

  tags = var.tags
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.pipeline.arn
  batch_size                         = var.batch_size
  maximum_batching_window_in_seconds = var.maximum_batching_window_seconds
  function_response_types            = var.function_response_types

  # Concurrency is capped via the function's reserved_concurrent_executions
  # (and mirrored by the in-process worker pool); the ESM inherits that cap.
  # Redrive of failed messages happens after the visibility timeout expires.
  # See README.md "Retry semantics".
}
