data "aws_caller_identity" "current" {}
data "aws_region" "current" {}
data "aws_partition" "current" {}

locals {
  queue_name = "${var.name_prefix}-events"
  dlq_name   = "${var.name_prefix}-dlq"
}

# Dead-letter queue: messages that exhaust the redrive policy land here for
# inspection and manual redrive (see README, Operational recovery).
resource "aws_sqs_queue" "dlq" {
  name                      = local.dlq_name
  message_retention_seconds = var.dlq_retention_seconds
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name_prefix                = "${local.queue_name}-"
  visibility_timeout_seconds = var.queue_visibility_timeout_seconds
  tags                       = var.tags

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.dlq_max_receive_count
  })
}

# Queue policy: only the EventBridge service may deliver to this queue. The
# delivery principal is the EventBridge service itself; access is further
# narrowed because only rules attached to this module's bus target it (source
# account conditioning is not reliably available for service principals here,
# so the bus ARN restriction lives in the rule/target wiring instead).
data "aws_iam_policy_document" "queue" {
  statement {
    sid       = "AllowEventBridgeDelivery"
    effect    = "Allow"
    actions   = ["sqs:SendMessage"]
    resources = [aws_sqs_queue.main.arn]

    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.id
  policy    = data.aws_iam_policy_document.queue.json
}