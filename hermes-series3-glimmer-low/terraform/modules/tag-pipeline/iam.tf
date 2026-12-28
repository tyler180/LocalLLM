data "aws_caller_identity" "current" {}

resource "aws_iam_role" "lambda" {
  name = "${local.name}-lambda"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { Service = "lambda.amazonaws.com" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "lambda" {
  name = "${local.name}-lambda"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "arn:aws:logs:*:${data.aws_caller_identity.current.account_id}:log-group:/aws/lambda/${local.name}:*"
      },
      {
        Effect   = "Allow"
        Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
        Resource = aws_sqs_queue.main.arn
      },
      {
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = jsondecode(var.cross_account_roles_json) # values are role ARNs
      },
      # Tagging is done from the assumed cross-account role, not by the
      # Lambda role directly. The cross-account role (below, instantiated
      # per workload account) is the only principal with tagging rights.
    ]
  })
}

resource "aws_lambda_function" "tag_compliance" {
  function_name = local.name
  role          = aws_iam_role.lambda.arn
  handler       = "bootstrap" # Go custom runtime
  runtime       = "provided.al2023"
  filename      = var.lambda_zip_path
  timeout       = 120
  memory_size   = 512
  environment {
    variables = merge(var.lambda_environment, {
      ACCOUNT_ENVIRONMENTS_JSON = var.account_environments_json
      CROSS_ACCOUNT_ROLES_JSON  = var.cross_account_roles_json
    })
  }
}

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = aws_lambda_function.tag_compliance.arn
  batch_size                         = var.batch_size
  function_response_types            = ["ReportBatchItemFailures"]
  maximum_batching_window_in_seconds = 5
}

# Cross-account role, to be instantiated once per workload account.
# When this module is deployed in a workload account, set
# central_account_id to the central account and this role lets the
# central Lambda tag resources there.
resource "aws_iam_role" "cross_account" {
  name = var.cross_account_role_name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::${var.central_account_id}:root" }
      Action    = "sts:AssumeRole"
      Condition = { StringEquals = { "sts:ExternalId" = var.external_id } }
    }]
  })
}

resource "aws_iam_role_policy" "cross_account" {
  name = var.cross_account_role_name
  role = aws_iam_role.cross_account.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["ec2:DescribeTags", "ec2:CreateTags"]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["rds:ListTagsForResource", "rds:AddTagsToResource"]
        Resource = "*"
      }
    ]
  })
}
