# EventBridge rule filtering CloudTrail API-call events down to the three
# resource-creating operations this pipeline manages, then targeting the
# work queue.
resource "aws_cloudwatch_event_rule" "create_events" {
  name           = "${local.name}-rule"
  event_bus_name = var.event_bus_name
  description    = "Route CloudTrail resource-creation events to the tag-compliance queue"

  event_pattern = jsonencode({
    source      = var.event_pattern_sources
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = var.event_pattern_names
    }
  })

  tags = var.tags
}

resource "aws_cloudwatch_event_target" "queue" {
  rule           = aws_cloudwatch_event_rule.create_events.name
  event_bus_name = aws_cloudwatch_event_rule.create_events.event_bus_name
  target_id      = "tag-compliance-queue"
  arn            = aws_sqs_queue.main.arn
}