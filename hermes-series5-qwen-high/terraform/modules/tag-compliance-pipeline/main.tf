data "aws_caller_identity" "current" {}
data "aws_region" "current" {}

locals {
  name = "${var.project_name}-${var.environment}"

  pipeline_account = coalesce(var.pipeline_account, data.aws_caller_identity.current.account_id)

  # Rendered into the Lambda's TAG_COMPLIANCE_CONFIG environment variable.
  pipeline_config = jsonencode({
    pipeline_account    = local.pipeline_account
    dry_run             = var.dry_run
    default_managedby   = var.default_managedby
    required_tags       = var.required_tags
    environments        = var.account_environment_mappings
    cross_account_roles = var.cross_account_role_arns
    concurrency         = var.reserved_concurrency
  })
}

# ---------------------------------------------------------------------------
# SQS: dead-letter queue and main queue with redrive
# ---------------------------------------------------------------------------

resource "aws_sqs_queue" "dlq" {
  name                      = "${local.name}-dlq"
  message_retention_seconds = 1209600 # 14 days: long enough to triage after incidents
  tags                      = var.tags
}

resource "aws_sqs_queue" "main" {
  name                       = "${local.name}-events"
  visibility_timeout_seconds = var.visibility_timeout_seconds
  message_retention_seconds  = var.message_retention_seconds
  receive_wait_time_seconds  = 20 # long polling: fewer empty receives, lower cost

  redrive_policy = jsonencode({
    deadLetterTargetArn = aws_sqs_queue.dlq.arn
    maxReceiveCount     = var.max_receive_count
  })

  tags = var.tags
}

# Allow EventBridge (the pipeline's own account) to send to the queue.
# Cross-account producers are added explicitly; nothing else can enqueue.
data "aws_iam_policy_document" "queue_policy" {
  statement {
    sid       = "AllowEventBridgeSendMessage"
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
      values   = [local.event_bus_arn]
    }
  }

  dynamic "statement" {
    for_each = length(var.cross_account_event_sources) > 0 ? [1] : []
    content {
      sid       = "AllowCrossAccountProducers"
      effect    = "Allow"
      actions   = ["sqs:SendMessage"]
      resources = [aws_sqs_queue.main.arn]

      principals {
        type        = "AWS"
        identifiers = [for acct in var.cross_account_event_sources : "arn:aws:iam::${acct}:root"]
      }
    }
  }
}

resource "aws_sqs_queue_policy" "main" {
  queue_url = aws_sqs_queue.main.url
  policy    = data.aws_iam_policy_document.queue_policy.json
}

locals {
  event_bus_arn = var.event_bus_name == "default" ? (
    "arn:aws:events:${data.aws_region.current.region}:${local.pipeline_account}:event-bus/default"
    ) : (
    "arn:aws:events:${data.aws_region.current.region}:${local.pipeline_account}:event-bus/${var.event_bus_name}"
  )
}

# Central event bus for the multi-account topology, only when a custom bus
# name is used. Member accounts forward matched CloudTrail events onto it.
resource "aws_cloudwatch_event_bus" "central" {
  count = var.event_bus_name != "default" ? 1 : 0
  name  = var.event_bus_name
  tags  = var.tags
}

data "aws_iam_policy_document" "event_bus_policy" {
  count = var.event_bus_name != "default" && length(var.cross_account_event_sources) > 0 ? 1 : 0

  statement {
    sid     = "AllowMemberAccountsPutEvents"
    effect  = "Allow"
    actions = ["events:PutEvents"]

    principals {
      type        = "AWS"
      identifiers = [for acct in var.cross_account_event_sources : "arn:aws:iam::${acct}:root"]
    }

    resources = [aws_cloudwatch_event_bus.central[0].arn]
  }
}

resource "aws_cloudwatch_event_bus_policy" "central" {
  count          = var.event_bus_name != "default" && length(var.cross_account_event_sources) > 0 ? 1 : 0
  event_bus_name = aws_cloudwatch_event_bus.central[0].name
  policy         = data.aws_iam_policy_document.event_bus_policy[0].json
}

# ---------------------------------------------------------------------------
# EventBridge rule: filter to the creation events we handle
# ---------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "creation_events" {
  name           = "${local.name}-creation-events"
  event_bus_name = var.event_bus_name
  description    = "Route EC2/RDS creation events to the tag compliance pipeline"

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
  rule           = aws_cloudwatch_event_rule.creation_events.name
  event_bus_name = var.event_bus_name
  target_id      = "tag-compliance-sqs"
  arn            = aws_sqs_queue.main.arn
}
