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
  name               = "${var.name}-lambda"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
}

# Least privilege: SQS only on this queue, describe+tag on EC2/RDS
# (resource-level tagging is not condition-filterable in these APIs),
# AssumeRole only into the allowlisted cross-account roles.
data "aws_iam_policy_document" "lambda" {
  statement {
    sid       = "SQS"
    actions   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
    resources = [aws_sqs_queue.main.arn]
  }
  statement {
    sid       = "EC2ReadAndTag"
    actions   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
    resources = ["*"]
  }
  statement {
    sid       = "RDSReadAndTag"
    actions   = ["rds:ListTagsForResource", "rds:AddTagsToResource"]
    resources = ["*"]
  }
  statement {
    sid       = "AssumeAllowlistedRoles"
    actions   = ["sts:AssumeRole"]
    resources = distinct(values(var.allowed_roles))
  }
  statement {
    sid       = "CloudWatchLogs"
    actions   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["arn:aws:logs:${data.aws_region.current.region}:${data.aws_caller_identity.current.account_id}:*"]
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "${var.name}-lambda"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

# Queue policy: only EventBridge (this account) may send, Lambda may poll.
data "aws_iam_policy_document" "queue" {
  statement {
    sid     = "EventBridgeSend"
    actions = ["sqs:SendMessage"]
    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }
    resources = [aws_sqs_queue.main.arn]
    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.creates.arn]
    }
  }
  statement {
    sid     = "LambdaPoll"
    actions = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes"]
    principals {
      type        = "AWS"
      identifiers = [aws_iam_role.lambda.arn]
    }
    resources = [aws_sqs_queue.main.arn]
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue.json
}
