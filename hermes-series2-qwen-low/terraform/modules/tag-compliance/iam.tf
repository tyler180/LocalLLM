# Least-privilege IAM for the Lambda execution role:
#  - consume the work queue only (no SendMessage, no queue creation)
#  - write CloudWatch logs
#  - read/write tags on EC2 instances, EBS volumes, and RDS DB instances
#  - assume only the explicitly allowlisted cross-account roles
data "aws_iam_policy_document" "lambda_assume" {
  statement {
    effect = "Allow"
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
    actions = ["sts:AssumeRole"]
  }
}

resource "aws_iam_role" "lambda" {
  name               = "${local.name}-lambda-role"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda_permissions" {
  statement {
    sid    = "ConsumeWorkQueue"
    effect = "Allow"
    actions = [
      "sqs:ReceiveMessage",
      "sqs:DeleteMessage",
      "sqs:GetQueueAttributes",
      "sqs:GetQueueUrl",
      "sqs:ChangeMessageVisibility",
    ]
    resources = [aws_sqs_queue.main.arn]
  }

  statement {
    sid    = "WriteLogs"
    effect = "Allow"
    actions = [
      "logs:CreateLogGroup",
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["arn:aws:logs:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:*"]
  }

  statement {
    sid       = "TagEC2Resources"
    effect    = "Allow"
    actions   = ["ec2:CreateTags", "ec2:DescribeTags"]
    resources = ["*"]

    # EC2 tagging APIs do not support resource-level permissions for
    # CreateTags on arbitrary resource types; scope by tag key instead.
    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/managedby"
      values   = [var.managed_by]
    }
  }

  statement {
    sid       = "ReadEC2Tags"
    effect    = "Allow"
    actions   = ["ec2:DescribeTags"]
    resources = ["*"]
  }

  statement {
    sid       = "TagRDSResources"
    effect    = "Allow"
    actions   = ["rds:AddTagsToResource", "rds:ListTagsForResource"]
    resources = ["*"]

    condition {
      test     = "StringEquals"
      variable = "aws:RequestTag/managedby"
      values   = [var.managed_by]
    }
  }

  dynamic "statement" {
    for_each = length(local.assumable_role_arns) > 0 ? [1] : []
    content {
      sid       = "AssumeAllowlistedRoles"
      effect    = "Allow"
      actions   = ["sts:AssumeRole"]
      resources = local.assumable_role_arns
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${local.name}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda_permissions.json
}

resource "aws_cloudwatch_log_group" "lambda" {
  name              = "/aws/lambda/${local.name}"
  retention_in_days = var.log_retention_days
  tags              = var.tags
}