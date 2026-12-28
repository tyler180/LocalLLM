# Least-privilege IAM for the tag enforcement Lambda.
#
# - Consume only from this pipeline's queue (receive/delete/visibility).
# - Write CloudTrail-independent structured logs to its own log group.
# - Tag EC2 instances/volumes and RDS instances. Wildcard resource ARNs are
#   required because EC2/RDS tag APIs do not support fine-grained resource
#   permissions for CreateTags; the condition keys below constrain by
#   requestor and region where possible.
# - Assume the enforcement role inside foreign accounts (allowlist passed in
#   as allowed_role_arns is enforced in application code; IAM additionally
#   scopes sts:AssumeRole to roles named like the configured assume role).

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
  name               = "${local.name}-role"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda" {
  # Queue consumption: this pipeline's queue only.
  statement {
    sid    = "ConsumeQueue"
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

  # Logging.
  statement {
    sid    = "WriteLogs"
    effect = "Allow"
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  # EC2 tag read/write.
  statement {
    sid    = "Ec2Tagging"
    effect = "Allow"
    actions = [
      "ec2:CreateTags",
      "ec2:DescribeTags",
    ]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = [var.lambda_region]
    }
  }

  # RDS tag read/write.
  statement {
    sid    = "RdsTagging"
    effect = "Allow"
    actions = [
      "rds:AddTagsToResource",
      "rds:ListTagsForResource",
    ]
    resources = ["arn:aws:rds:*:*:db:*"]
  }
}

# Cross-account tagging: assume the enforcement role in each target account
# (keys of account_env_map). Application code additionally enforces the exact
# assumed-role ARN allowlist from events; IAM scopes sts:AssumeRole to roles
# named like the configured assume role name in mapped accounts only.
resource "aws_iam_role_policy" "lambda_cross_account" {
  name = "${local.name}-cross-account"
  role = aws_iam_role.lambda.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid    = "AssumeEnforcementRole"
        Effect = "Allow"
        Action = ["sts:AssumeRole"]
        Resource = [
          for acct in keys(var.account_env_map) :
          "arn:aws:iam::${acct}:role/${var.assume_role_name}"
        ]
      }
    ]
  })
}

# Trust policy on the cross-account enforcement role template is deployed per
# target account by that account's own stack (see README); it must trust this
# pipeline's Lambda role. We export the ARN so operators can wire it.