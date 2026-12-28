# Event filtering happens here: only the three governed API calls from the
# two governed services, via CloudTrail management events, are forwarded.
# Everything else never reaches the queue (and therefore never the Lambda).
resource "aws_cloudwatch_event_rule" "cloudtrail" {
  name           = "${local.name}-cloudtrail-api-calls"
  description    = "Forward governed resource-creation API calls to the tag compliance queue"
  event_bus_name = "default"

  event_pattern = jsonencode({
    source      = var.event_sources
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = var.event_names
    }
  })

  tags = local.common_tags
}

resource "aws_cloudwatch_event_target" "sqs" {
  rule           = aws_cloudwatch_event_rule.cloudtrail.name
  target_id      = "tag-compliance-queue"
  arn            = aws_sqs_queue.main.arn
  event_bus_name = "default"
}
