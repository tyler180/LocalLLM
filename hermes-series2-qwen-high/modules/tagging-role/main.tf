# ---------------------------------------------------------------------------
# Trust policy: only the pipeline accounts may assume this role, optionally
# gated by an external id and source region.
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "trust" {
  statement {
    sid     = "AllowPipelineAssume"
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type        = "AWS"
      identifiers = [for id in var.trust_account_ids : "arn:aws:iam::${id}:root"]
    }

    dynamic "condition" {
      for_each = var.external_id != null ? [1] : []
      content {
        test     = "StringEquals"
        variable = "sts:ExternalId"
        values   = [var.external_id]
      }
    }

    dynamic "condition" {
      for_each = var.trusted_regions != null ? [1] : []
      content {
        test     = "StringEquals"
        variable = "aws:RequestedRegion"
        values   = var.trusted_regions
      }
    }
  }
}

resource "aws_iam_role" "this" {
  name                 = var.name
  assume_role_policy   = data.aws_iam_policy_document.trust.json
  max_session_duration = 3600
  tags                 = var.tags
}

# ---------------------------------------------------------------------------
# Permission policy: discover and tag EC2 instances, EBS volumes and RDS
# instances. Read actions are scoped to the pipeline's needs; tag actions
# cannot be ARN-scoped because resources are created dynamically.
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "tag" {
  statement {
    sid       = "EC2DiscoverAndTag"
    effect    = "Allow"
    actions   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
    resources = ["*"]
  }

  statement {
    sid       = "RDSDiscoverAndTag"
    effect    = "Allow"
    actions   = ["rds:DescribeDBInstances", "rds:AddTagsToResource"]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "tag" {
  name   = "${var.name}-tag"
  role   = aws_iam_role.this.id
  policy = data.aws_iam_policy_document.tag.json
}