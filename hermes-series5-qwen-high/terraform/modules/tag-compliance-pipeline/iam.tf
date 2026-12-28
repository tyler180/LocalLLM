# ---------------------------------------------------------------------------
# Least-privilege IAM for the Lambda execution role
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    effect  = "Allow"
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
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda_permissions" {
  # CloudWatch Logs
  statement {
    sid    = "WriteLogs"
    effect = "Allow"
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  # Consume the work queue only (never the DLQ: failed messages must be
  # triaged by operators, not silently retried by the pipeline).
  statement {
    sid    = "ConsumeWorkQueue"
    effect = "Allow"
    actions = [
      "sqs:ReceiveMessage",
      "sqs:DeleteMessage",
      "sqs:GetQueueAttributes",
      "sqs:GetQueueUrl",
    ]
    resources = [aws_sqs_queue.main.arn]
  }

  # Read tags / detect Auto Scaling management on EC2 resources.
  # EC2 Describe* do not support resource-level restrictions; scoped as
  # tightly as the API allows.
  statement {
    sid    = "ReadEC2ForTagging"
    effect = "Allow"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
    ]
    resources = ["*"]
  }

  # Apply tags. EC2 CreateTags and RDS tagging APIs do not support
  # resource-level permissions; the code-level allowlist (config
  # cross_account_roles + environment mappings) is the real blast-radius
  # control, and the cross-account role trust policy below adds IAM
  # enforcement.
  statement {
    sid    = "ApplyECTags"
    effect = "Allow"
    actions = [
      "ec2:CreateTags",
    ]
    resources = ["*"]
  }

  statement {
    sid    = "ApplyRDSTags"
    effect = "Allow"
    actions = [
      "rds:AddTagsToResource",
      "rds:ListTagsForResource",
    ]
    resources = ["*"]
  }

  # Assume only the explicitly allowlisted cross-account roles.
  dynamic "statement" {
    for_each = length(var.cross_account_role_arns) > 0 ? [1] : []
    content {
      sid       = "AssumeAllowlistedRoles"
      effect    = "Allow"
      actions   = ["sts:AssumeRole"]
      resources = values(var.cross_account_role_arns)
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${local.name}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_permissions.json
}
