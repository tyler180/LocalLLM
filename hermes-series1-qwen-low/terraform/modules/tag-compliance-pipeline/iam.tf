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
  tags               = local.common_tags
}

data "aws_iam_policy_document" "lambda" {
  # 1. Logging only.
  statement {
    sid       = "WriteLogs"
    effect    = "Allow"
    actions   = ["logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["${aws_cloudwatch_log_group.lambda.arn}:*"]
  }

  # 2. Consume the queue only (no SendMessage, no queue management).
  statement {
    sid    = "ConsumeQueue"
    effect = "Allow"
    actions = [
      "sqs:ReceiveMessage",
      "sqs:ChangeMessageVisibility",
      "sqs:DeleteMessage",
      "sqs:GetQueueAttributes",
      "sqs:GetQueueUrl",
    ]
    resources = [aws_sqs_queue.main.arn]
  }

  # 3. Read + tag EC2 resources. EC2 does not support resource-level
  #    permissions for these actions, hence Resource "*"; scope is enforced by
  #    the EventBridge filter upstream and by the account/env mapping in code.
  statement {
    sid    = "Ec2Tagging"
    effect = "Allow"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
      "ec2:CreateTags",
    ]
    resources = ["*"]
  }

  # 4. Read + tag RDS resources: resource-level permissions ARE supported.
  statement {
    sid       = "RdsTagging"
    effect    = "Allow"
    actions   = ["rds:ListTagsForResource", "rds:AddTagsToResource"]
    resources = ["arn:aws:rds:*:${data.aws_caller_identity.current.account_id}:*"]
  }

  # 5. Cross-account tagging role assumption, restricted to the allowlist.
  dynamic "statement" {
    for_each = length(var.role_allowlist) > 0 ? [1] : []
    content {
      sid       = "AssumeMemberRoles"
      effect    = "Allow"
      actions   = ["sts:AssumeRole"]
      resources = var.role_allowlist
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${local.name}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}
