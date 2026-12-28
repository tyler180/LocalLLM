# SQS: main queue + DLQ with redrive policy.

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name_prefix}-dlq"
  message_retention_seconds = var.dlq_retention_seconds
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name_prefix}-events"
  message_retention_seconds  = var.queue_retention_seconds
  visibility_timeout_seconds = 300 # >= Lambda timeout so in-flight work is not duplicated prematurely
  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })
  tags = var.tags
}

# Allow EventBridge (the rule below) to enqueue into the main queue.
data "aws_iam_policy_document" "queue_ingest" {
  statement {
    sid       = "AllowEventBridgeSend"
    effect    = "Allow"
    actions   = ["sqs:SendMessage"]
    resources = [aws_sqs_queue.main.arn]

    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }

    # Confused-deputy protection: only our rule in this account may send.
    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.cloudtrail_calls.arn]
    }
    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [var.home_account_id]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue_ingest.json
}

# Allow the Lambda execution role to consume from the queue.
data "aws_iam_policy_document" "lambda_consume" {
  statement {
    sid       = "ConsumeMainQueue"
    effect    = "Allow"
    actions   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:ChangeMessageVisibility"]
    resources = [aws_sqs_queue.main.arn]
  }
}

resource "aws_sqs_queue_policy" "lambda_consume" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.lambda_consume.json
}
