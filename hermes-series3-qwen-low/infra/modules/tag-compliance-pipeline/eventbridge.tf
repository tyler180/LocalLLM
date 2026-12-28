# EventBridge rule: filter CloudTrail API-call events down to the three
# resource-creating events this pipeline governs, then target the SQS queue.

resource "aws_cloudwatch_event_rule" "cloudtrail_calls" {
  name           = "${var.name_prefix}-resource-creation"
  description    = "Route CloudTrail resource-creation events to the tag compliance pipeline"
  event_bus_name = "default"

  event_pattern = jsonencode({
    source      = ["aws.ec2", "aws.rds"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  })

  tags = var.tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule           = aws_cloudwatch_event_rule.cloudtrail_calls.name
  target_id      = "tag-compliance-queue"
  arn            = aws_sqs_queue.main.arn
  event_bus_name = "default"

  # Retry semantics: EventBridge retries delivery a small number of times;
  # anything still failing lands via the queue's own redrive to the DLQ.
  retry_policy {
    maximum_event_age_in_seconds = 3600
    maximum_retry_attempts       = 3
  }

  dead_letter_config {
    arn = aws_sqs_queue.dlq.arn
  }
}
