# ---------------------------------------------------------------------------
# SQS main queue: receives EventBridge-matched CloudTrail API call events.
# Redrive policy sends poison messages (repeated transient failures) to the
# DLQ after max_receive_count attempts.
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${var.name}-dlq"
  message_retention_seconds = 1209600 # 14 days: enough time for operational recovery
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${var.name}-queue"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = 345600 # 4 days
  receive_wait_time_seconds  = 10     # long polling reduces cost and latency

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })

  tags = var.tags
}

# ---------------------------------------------------------------------------
# EventBridge rule: filters CloudTrail management events down to the
# resource-creating API calls the pipeline handles. The rule targets the
# queue directly (no Lambda invocation), so the Lambda only runs when the
# ESM polls the queue.
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "main" {
  name          = "${var.name}-rule"
  event_pattern = var.event_patterns
}

resource "aws_cloudwatch_event_target" "queue" {
  rule = aws_cloudwatch_event_rule.main.name
  arn  = aws_sqs_queue.main.arn
}

# Allow EventBridge to send messages to the queue. Scoped to this rule only.
data "aws_iam_policy_document" "queue_policy" {
  statement {
    sid       = "AllowEventBridgeSend"
    effect    = "Allow"
    actions   = ["sqs:SendMessage"]
    resources = [aws_sqs_queue.main.arn]

    principals {
      type        = "Service"
      identifiers = ["events.amazonaws.com"]
    }

    condition {
      test     = "ArnEquals"
      variable = "aws:SourceArn"
      values   = [aws_cloudwatch_event_rule.main.arn]
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.url
  policy    = data.aws_iam_policy_document.queue_policy.json
}

# ---------------------------------------------------------------------------
# Lambda event source mapping with partial batch item failures: only the
# messages the pipeline marks as transiently failed are redelivered; the rest
# of the batch is acknowledged even if some messages failed.
# ---------------------------------------------------------------------------

resource "aws_lambda_event_source_mapping" "sqs" {
  event_source_arn                   = aws_sqs_queue.main.arn
  function_name                      = var.lambda_function_arn
  batch_size                         = 10
  maximum_batching_window_in_seconds = 5
  function_response_types            = ["ReportBatchItemFailures"]

  # Scale-out bound: at most 4 concurrent Lambda instances x 5-message
  # internal concurrency = at most 20 in-flight tag operations cluster-wide,
  # protecting EC2/RDS tag APIs from throttling.
  scaling_config {
    maximum_concurrency = 4
  }
}