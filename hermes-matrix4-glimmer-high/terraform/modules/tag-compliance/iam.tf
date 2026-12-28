# Least-privilege IAM.
#
# The execution role can only: write its own logs, receive/delete from
# this one queue, call the narrow set of Describe/CreateTags/AddTags
# APIs needed, and assume *only* the allowlisted cross-account roles.
# EC2/RDS tagging APIs require Resource "*" (AWS does not support
# resource-level conditions for these actions); the blast radius is
# bounded by the allowlist and by what the handler is coded to call.

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    effect  = "Allow"
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "lambda" {
  name_prefix        = "${var.name_prefix}-lambda-"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
  tags               = var.tags
}

data "aws_iam_policy_document" "lambda" {
  statement {
    sid    = "Logs"
    effect = "Allow"
    actions = [
      "logs:CreateLogGroup",
      "logs:CreateLogStream",
      "logs:PutLogEvents",
    ]
    resources = ["*"]
  }

  statement {
    sid    = "ReadAndDeleteFromOwnQueue"
    effect = "Allow"
    actions = [
      "sqs:ReceiveMessage",
      "sqs:DeleteMessage",
      "sqs:GetQueueAttributes",
    ]
    resources = [aws_sqs_queue.events.arn]
  }

  statement {
    sid    = "DescribeAndTagEC2"
    effect = "Allow"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
      "ec2:CreateTags",
    ]
    resources = ["*"]
  }

  statement {
    sid    = "DescribeAndTagRDS"
    effect = "Allow"
    actions = [
      "rds:DescribeDBInstances",
      "rds:AddTagsToResource",
    ]
    resources = ["*"]
  }

  dynamic "statement" {
    for_each = length(local.cross_account_role_arns) > 0 ? [1] : []
    content {
      sid       = "AssumeAllowlistedCrossAccountRoles"
      effect    = "Allow"
      actions   = ["sts:AssumeRole"]
      resources = local.cross_account_role_arns
    }
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${var.name_prefix}-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

# Queue policy: EventBridge (aws.events) may send only when the event
# comes from this rule (aws:SourceArn). No other principal may send.
data "aws_iam_policy_document" "queue_send" {
  statement {
    sid    = "AllowEventBridgeRuleToSend"
    effect = "Allow"
    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }
    actions   = ["sqs:SendMessage"]
    resources = [aws_sqs_queue.events.arn]
    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.tag_events.arn]
    }
  }
}
