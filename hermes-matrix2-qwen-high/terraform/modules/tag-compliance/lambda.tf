locals {
  function_name = "${var.name_prefix}-lambda"
}

resource "aws_cloudwatch_log_group" "fn" {
  name              = "/aws/lambda/${local.function_name}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "this" {
  function_name                  = local.function_name
  description                    = "Enforces required tags on newly created EC2, EBS and RDS resources from CloudTrail events."
  role                           = aws_iam_role.exec.arn
  runtime                        = "provided.al2023"
  architectures                  = [var.lambda_architecture]
  handler                        = "bootstrap"
  filename                       = var.lambda_archive_path
  timeout                        = var.function_timeout
  memory_size                    = var.memory_size
  publish                        = false
  reserved_concurrent_executions = var.reserved_concurrent_executions

  environment {
    variables = {
      ENV_ACCOUNT_MAP    = jsonencode(var.env_account_map)
      REQUIRED_TAGS      = join(",", var.required_tags)
      MANAGEDBY_DEFAULT  = var.managedby_default
      DRY_RUN            = var.dry_run ? "true" : "false"
      ALLOWED_ROLE_NAMES = join(",", var.allowed_role_names)
      ROLE_ARN_TEMPLATE  = var.role_arn_template
      SELF_ACCOUNT_ID    = data.aws_caller_identity.current.account_id
      MAX_INFLIGHT       = tostring(var.maximum_concurrency)
      MAX_RETRIES        = "3"
    }
  }

  depends_on = [
    aws_cloudwatch_log_group.fn,
    aws_iam_role_policy.exec,
  ]

  tags = var.tags
}

# Event source mapping: pulls from the main queue and enables partial batch
# failure reporting so only genuinely failed messages are redelivered.
# Concurrency is bounded by the function's reserved_concurrent_executions
# (the provider's aws_lambda_event_source_mapping has no maximum_concurrency
# argument in v5.x).
resource "aws_lambda_event_source_mapping" "this" {
  event_source_arn = aws_sqs_queue.main.arn
  function_name    = aws_lambda_function.this.arn

  batch_size              = var.batch_size
  function_response_types = ["ReportBatchItemFailures"]
}