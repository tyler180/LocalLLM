# Lambda function, event source mapping (partial batch failures), and the
# least-privilege execution role.

data "archive_file" "lambda" {
  type        = "zip"
  source_file = var.lambda_package_path
  output_path = "${path.module}/.build/${var.name_prefix}-lambda.zip"
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws lambda/${var.name_prefix}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}

resource "aws_lambda_function" "processor" {
  function_name    = "${var.name_prefix}-processor"
  description      = "Enforces mandatory resource tags from CloudTrail resource-creation events"
  role             = aws_iam_role.lambda.arn
  handler          = "main" # provided.al2023 bootstrap binary
  runtime          = "provided.al2023"
  filename         = data.archive_file.lambda.output_path
  source_code_hash = data.archive_file.lambda.output_base64sha256
  timeout          = 120 # < queue visibility timeout (300s)
  memory_size      = 256

  environment {
    variables = {
      TAG_ENVIRONMENT_MAP = join(",", [
        for acct, env in var.environment_account_map : "${acct}=${env}"
      ])
      TAG_MANAGEDBY_VALUE     = var.managed_by_value
      TAG_HOME_ACCOUNT        = var.home_account_id
      TAG_CROSS_ACCOUNT_ROLE  = var.cross_account_role_arn_pattern
      TAG_CROSS_ACCOUNT_ROLES = join(",", [for k, v in var.cross_account_role_arns : "${k}=${v}"])
      TAG_ALLOWED_ACCOUNTS    = join(",", var.allowed_accounts)
      TAG_EXTERNAL_ID         = var.cross_account_external_id
      TAG_DRY_RUN             = var.dry_run ? "true" : "false"
      TAG_MAX_CONCURRENCY     = tostring(var.max_concurrency)
    }
  }

  # Hard bound on Lambda-level concurrency to complement the in-process
  # semaphore (which bounds simultaneous tag writes within one invocation).
  reserved_concurrent_executions = var.max_concurrency

  architectures = ["arm64"]
  tags          = var.tags

  depends_on = [aws_cloudwatch_log_group.lambda]
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn = aws_sqs_queue.main.arn
  function_name    = aws_lambda_function.processor.arn
  batch_size       = var.batch_size
  # ReportBatchItemFailures is the Lambda API enum for partial batch failure
  # reporting (response mode: PartialBatchItemFailures; the handler returns
  # BatchItemFailures with messageReceiptHandles).
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_batching_window_in_seconds = 0 # drain immediately; tagging latency matters
  # NOTE: no maximum_concurrency here — it was removed in AWS provider v6.
  # The limit is enforced by reserved_concurrent_executions on the function
  # above (same value), which bounds total consumer concurrency.
}

data "aws_iam_policy_document" "assume_lambda" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "lambda" {
  name               = "${var.name_prefix}-lambda-role"
  assume_role_policy = data.aws_iam_policy_document.assume_lambda.json
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda" {
  # Logging only.
  statement {
    sid       = "WriteLogs"
    effect    = "Allow"
    actions   = ["logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  # Tag EC2 instances and volumes. Scoped to CreateTags/Describe; no
  # RunInstances, no destructive actions. Cross-account writes happen through
  # assumed roles, which never present these credentials.
  #
  # NOTE: no aws:ResourceTag condition here on purpose — freshly created
  # resources carry no tags yet, so a condition on managedby would block the
  # exact writes this pipeline exists to perform. The account-scoped ARNs are
  # the boundary.
  statement {
    sid     = "TagEC2"
    effect  = "Allow"
    actions = ["ec2:CreateTags", "ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:DescribeTags"]

    resources = [
      "arn:aws:ec2:*:${var.home_account_id}:instance/*",
      "arn:aws:ec2:*:${var.home_account_id}:volume/*",
    ]
  }

  # Tag RDS instances in the home account.
  statement {
    sid       = "TagRDS"
    effect    = "Allow"
    actions   = ["rds:AddTagsToResource", "rds:ListTagsForResource", "rds:DescribeDBInstances"]
    resources = ["arn:aws:rds:*:${var.home_account_id}:db:*"]
  }

  # Assume cross-account tagging roles, but only the configured ones, and
  # only with the configured external ID (confused-deputy protection).
  statement {
    sid     = "AssumeCrossAccountTaggingRoles"
    effect  = "Allow"
    actions = ["sts:AssumeRole"]
    resources = compact(distinct(concat(
      values(var.cross_account_role_arns),
      [for acct in distinct(concat(keys(var.environment_account_map), var.allowed_accounts)) :
      format(var.cross_account_role_arn_pattern, acct)]
    )))

    dynamic "condition" {
      for_each = var.cross_account_external_id != "" ? [1] : []
      content {
        test     = "StringEquals"
        variable = "sts:ExternalId"
        values   = [var.cross_account_external_id]
      }
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${var.name_prefix}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}
