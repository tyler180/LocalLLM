# Central event bus. Member accounts forward their tag-relevant CloudTrail
# events (matched by their local rules) onto this bus via PutEvents; the bus
# policy below allowlists exactly those accounts.
resource "aws_cloudwatch_event_bus" "this" {
  name = "${var.name_prefix}-bus"
  tags = var.tags
}

data "aws_iam_policy_document" "bus_external" {
  count = length(var.external_event_bus_account_ids) > 0 ? 1 : 0

  statement {
    sid       = "AllowMemberAccountsToPutEvents"
    effect    = "Allow"
    actions   = ["events:PutEvents"]
    resources = [aws_cloudwatch_event_bus.this.arn]

    principals {
      type        = "AWS"
      identifiers = var.external_event_bus_account_ids
    }
  }
}

resource "aws_cloudwatch_event_bus_policy" "external" {
  count          = length(var.external_event_bus_account_ids) > 0 ? 1 : 0
  event_bus_name = aws_cloudwatch_event_bus.this.name
  policy         = data.aws_iam_policy_document.bus_external[0].json
}

# Event filtering happens here, at the bus: only the three create APIs of
# interest are matched, and the input transformer strips the EventBridge
# envelope down to the CloudTrail event body before it reaches SQS.
resource "aws_cloudwatch_event_rule" "ec2_api_calls" {
  name           = "${var.name_prefix}-ec2-create"
  description    = "Route EC2 RunInstances and CreateVolume CloudTrail events to the tag-compliance queue."
  event_bus_name = aws_cloudwatch_event_bus.this.name

  event_pattern = jsonencode({
    source      = ["aws.ec2"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume"]
    }
  })
}

resource "aws_cloudwatch_event_rule" "rds_api_calls" {
  name           = "${var.name_prefix}-rds-create"
  description    = "Route RDS CreateDBInstance CloudTrail events to the tag-compliance queue."
  event_bus_name = aws_cloudwatch_event_bus.this.name

  event_pattern = jsonencode({
    source      = ["aws.rds"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["CreateDBInstance"]
    }
  })
}

resource "aws_cloudwatch_event_target" "ec2_to_queue" {
  rule           = aws_cloudwatch_event_rule.ec2_api_calls.name
  event_bus_name = aws_cloudwatch_event_bus.this.name
  arn            = aws_sqs_queue.main.arn

  # Deliver only the CloudTrail event body ($.detail) as the SQS message.
  input_transformer {
    input_paths = {
      detail = "$.detail"
    }
    input_template = "\"<detail>\""
  }
}

resource "aws_cloudwatch_event_target" "rds_to_queue" {
  rule           = aws_cloudwatch_event_rule.rds_api_calls.name
  event_bus_name = aws_cloudwatch_event_bus.this.name
  arn            = aws_sqs_queue.main.arn

  input_transformer {
    input_paths = {
      detail = "$.detail"
    }
    input_template = "\"<detail>\""
  }
}