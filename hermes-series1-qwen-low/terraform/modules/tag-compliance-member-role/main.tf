terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

data "aws_iam_policy_document" "assume" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type        = "AWS"
      identifiers = [for id in var.trusted_account_ids : "arn:aws:iam::${id}:root"]
    }

    # Optional hardening: set external_id or restrict aws:SourceArn to the
    # pipeline Lambda role ARNs once known.
    dynamic "condition" {
      for_each = length(var.trusted_account_ids) > 0 && var.external_id != "" ? [1] : []
      content {
        test     = "StringEquals"
        variable = "sts:ExternalId"
        values   = [var.external_id]
      }
    }
  }
}

data "aws_iam_policy_document" "tag" {
  statement {
    sid    = "Ec2Tagging"
    effect = "Allow"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
      "ec2:CreateTags",
    ]
    resources = ["*"] # EC2 tagging does not support resource-level permissions
  }

  statement {
    sid       = "RdsTagging"
    effect    = "Allow"
    actions   = ["rds:ListTagsForResource", "rds:AddTagsToResource"]
    resources = ["arn:aws:rds:*:*:db:*", "arn:aws:rds:*:*:snapshot:*"]
  }
}

resource "aws_iam_role" "this" {
  name               = var.name
  assume_role_policy = data.aws_iam_policy_document.assume.json
  tags               = var.tags
}

resource "aws_iam_role_policy" "tag" {
  name   = "${var.name}-tag-policy"
  role   = aws_iam_role.this.id
  policy = data.aws_iam_policy_document.tag.json
}

output "role_arn" {
  value       = aws_iam_role.this.arn
  description = "Add this ARN to the pipeline's role_allowlist."
}
