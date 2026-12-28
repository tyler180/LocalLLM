# Lambda function (custom runtime: the Go binary is packaged as `bootstrap`
# by the Makefile; see README "Build and packaging").
resource "aws_lambda_function" "tag_compliance" {
  function_name    = local.name
  role             = aws_iam_role.lambda.arn
  architectures    = [var.lambda_architecture]
  timeout          = var.lambda_timeout_seconds
  memory_size      = var.lambda_memory_mb
  package_type     = "Zip"
  filename         = var.lambda_package_path
  source_code_hash = var.lambda_package_path != null ? filebase64sha256(var.lambda_package_path) : null
  handler          = "not.used" # custom runtime ignores handler
  runtime          = "provided.al2023"

  environment {
    variables = local.lambda_env
  }

  # Hard cap on concurrent executions: the event source mapping scales with
  # this, so in-flight processing never exceeds five (the application's
  # documented and enforced limit).
  reserved_concurrent_executions = min(var.max_concurrency, 5)

  tags = var.tags
}

resource "aws_lambda_permission" "sqs_invoke" {
  statement_id  = "AllowSQSInvoke"
  action        = "lambda:InvokeFunction"
  function_name = aws_lambda_function.tag_compliance.function_name
  principal     = "sqs.amazonaws.com"
  source_arn    = aws_sqs_queue.main.arn
}

# Event source mapping with partial batch failure reporting so only
# retryable messages are redelivered. Concurrency is capped by the
# function's reserved_concurrent_executions (see above); the ESM scales
# with that cap.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn               = aws_sqs_queue.main.arn
  function_name                  = aws_lambda_function.tag_compliance.arn
  batch_size                     = var.batch_size
  function_response_types        = ["ReportBatchItemFailures"]
  bisect_batch_on_function_error = true

  depends_on = [
    aws_lambda_permission.sqs_invoke,
    aws_cloudwatch_log_group.lambda,
  ]
}