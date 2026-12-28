data "aws_iam_policy_document" "exec_assume" {
  statement {
    effect = "Allow"

    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }

    actions = ["sts:AssumeRole"]
  }
}

resource "aws_iam_role" "exec" {
  name               = "${var.name_prefix}-lambda-role"
  assume_role_policy = data.aws_iam_policy_document.exec_assume.json
  tags               = var.tags
}

# Least-privilege execution policy:
#  - writes only its own log streams
#  - polls only the two queues this module owns
#  - may assume only allowlisted role NAMES in any account (the trust side in
#    each target account is the real boundary; the allowlist keeps the IAM
#    policy tight and auditable)
#  - EC2 describe/tag and RDS describe/tag only; no delete, no launch, no
#    IAM, no S3
data "aws_iam_policy_document" "exec" {
  statement {
    sid    = "WriteLogs"
    effect = "Allow"
    actions = [
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["${aws_cloudwatch_log_group.fn.arn}:*"]
  }

  statement {
    sid    = "PollQueues"
    effect = "Allow"
    actions = [
      "sqs:GetQueueAttributes",
      "sqs:GetQueueUrl",
      "sqs:ReceiveMessage",
      "sqs:DeleteMessage",
    ]
    resources = [
      aws_sqs_queue.main.arn,
      aws_sqs_queue.dlq.arn,
    ]
  }

  statement {
    sid     = "AssumeAllowlistedCrossAccountRoles"
    effect  = "Allow"
    actions = ["sts:AssumeRole"]
    resources = [
      for role in var.allowed_role_names :
      "arn:${data.aws_partition.current.partition}:iam::*:role/${role}"
    ]
  }

  statement {
    # Describe* actions do not support resource-level permissions for these
    # APIs; scoping is enforced by the write actions below instead.
    sid    = "ReadResources"
    effect = "Allow"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
      "rds:DescribeDBInstances",
    ]
    resources = ["*"]
  }

  statement {
    sid     = "TagEC2"
    effect  = "Allow"
    actions = ["ec2:CreateTags"]
    resources = [
      "arn:${data.aws_partition.current.partition}:ec2:${data.aws_region.current.name}:${data.aws_caller_identity.current.account_id}:instance/*",
      "arn:${data.aws_partition.current.partition}:ec2:${data.aws_region.current.name}:${data.aws_caller_identity.current.account_id}:volume/*",
    ]
  }

  statement {
    sid     = "TagRDS"
    effect  = "Allow"
    actions = ["rds:AddTagsToResource"]
    resources = [
      "arn:${data.aws_partition.current.partition}:rds:${data.aws_region.current.name}:${data.aws_caller_identity.current.account_id}:db:*",
    ]
  }
}

resource "aws_iam_role_policy" "exec" {
  name   = "${var.name_prefix}-exec"
  role   = aws_iam_role.exec.id
  policy = data.aws_iam_policy_document.exec.json
}