# -----------------------------------------------------------------------------
# EventBridge rule: only the three supported create APIs, only management
# (write) events, delivered to the central pipeline queue.
# -----------------------------------------------------------------------------

resource "aws_cloudwatch_event_rule" "create_events" {
  name           = "${var.name}-tag-relevant-creates"
  description    = "Forward tag-relevant create API calls to the tag compliance pipeline"
  event_bus_name = "default"

  event_pattern = jsonencode({
    source        = ["aws.ec2", "aws.rds"]
    "detail-type" = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
      # Service-level events (e.g. launched by ASG service principal) still
      # arrive; the pipeline skips ASG-managed resources in code.
    }
  })

  tags = var.tags
}

resource "aws_cloudwatch_event_target" "pipeline_queue" {
  rule           = aws_cloudwatch_event_rule.create_events.name
  event_bus_name = aws_cloudwatch_event_rule.create_events.event_bus_name
  target_id      = "tag-pipeline-queue"
  arn            = var.pipeline_queue_arn

  # InputTransformer is unnecessary: the pipeline parses the full
  # EventBridge envelope itself. Dead-letter on the target side prevents
  # event loss if the queue policy rejects delivery.
  dead_letter_config {
    arn = aws_sqs_queue.rule_dlq.arn
  }
}

resource "aws_sqs_queue" "rule_dlq" {
  name                      = "${var.name}-eventbridge-dlq"
  message_retention_seconds = 1209600
  tags                      = var.tags
}

# -----------------------------------------------------------------------------
# Cross-account tagging role: assumed by the pipeline account, scoped to
# tag reads/writes only. No EC2/RDS data-plane permissions.
# -----------------------------------------------------------------------------

data "aws_iam_policy_document" "role_assume" {
  statement {
    actions = ["sts:AssumeRole"]

    principals {
      type        = "AWS"
      identifiers = ["arn:aws:iam::${var.pipeline_account_id}:root"]
    }

    condition {
      test     = "ArnLike"
      variable = "aws:SourceArn"
      # Restrict assumption to the pipeline Lambda in the pipeline account.
      values = ["arn:aws:lambda:*:${var.pipeline_account_id}:function/*"]
    }

    condition {
      test     = "StringEquals"
      variable = "aws:SourceAccount"
      values   = [var.pipeline_account_id]
    }
  }
}

data "aws_iam_policy_document" "tagging" {
  statement {
    sid       = "ReadTags"
    actions   = ["ec2:DescribeTags", "rds:ListTagsForResource"]
    resources = ["*"]
  }

  statement {
    sid       = "ApplyTags"
    actions   = ["ec2:CreateTags", "rds:AddTagsToResource"]
    resources = ["*"]
  }
}

resource "aws_iam_role" "tagging" {
  name               = var.tagging_role_name
  assume_role_policy = data.aws_iam_policy_document.role_assume.json
  tags               = var.tags
}

resource "aws_iam_role_policy" "tagging" {
  name   = "${var.tagging_role_name}-policy"
  role   = aws_iam_role.tagging.id
  policy = data.aws_iam_policy_document.tagging.json
}
