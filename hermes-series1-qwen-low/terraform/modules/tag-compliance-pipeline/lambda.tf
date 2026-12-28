resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.log_retention_days
  tags              = local.common_tags
}

resource "aws_lambda_function" "tag_compliance" {
  function_name                  = local.name
  description                    = "Enforce mandated tags on EC2/RDS resources created via CloudTrail events"
  role                           = aws_iam_role.lambda.arn
  filename                       = var.lambda_zip_path
  source_code_hash               = filebase64sha256(var.lambda_zip_path)
  handler                        = "bootstrap"
  runtime                        = "provided.al2023"
  architectures                  = [var.lambda_architecture]
  timeout                        = 120 # batch of <=10 events, concurrency-bounded
  memory_size                    = 256
  reserved_concurrent_executions = var.reserved_concurrency

  environment {
    variables = {
      DRY_RUN            = tostring(var.dry_run)
      ACCOUNT_ENV_MAP    = jsonencode(var.account_env_map)
      MANAGED_BY_DEFAULT = var.managed_by_default
      ROLE_ALLOWLIST     = jsonencode(var.role_allowlist)
      MAX_CONCURRENCY    = tostring(var.max_concurrency)
      HOME_ACCOUNT       = data.aws_caller_identity.current.account_id
    }
  }

  depends_on = [aws_cloudwatch_log_group.lambda]
  tags       = local.common_tags
}

# Event source mapping: batch of 10, partial batch failure reporting so only
# genuinely failed messages are redelivered.
resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tag_compliance.arn
  batch_size                         = 10
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]
  scaling_config {
    maximum_concurrency = var.reserved_concurrency
  }

  # Queue ARNs are stable; no filtering needed here because the EventBridge
  # rule already filters by event/source. FilterCriteria on SQS records would
  # only add fragility.
}
