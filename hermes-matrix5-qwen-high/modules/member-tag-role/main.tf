# Deploys INTO a member account (use a provider alias pointed at that
# account). Creates the tagging role the hub pipeline assumes, with a trust
# policy restricted to the hub account and optional ExternalId.
terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

data "aws_caller_identity" "current" {}

locals {
  name = "${var.project}-${var.environment}"
}

data "aws_iam_policy_document" "trust" {
  statement {
    sid     = "TrustHubAccount"
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type        = "AWS"
      identifiers = ["arn:aws:iam::${var.hub_account_id}:root"]
    }

    dynamic "condition" {
      for_each = var.external_id != "" ? [1] : []
      content {
        test     = "StringEquals"
        variable = "sts:ExternalId"
        values   = [var.external_id]
      }
    }
  }
}

data "aws_iam_policy_document" "tagging" {
  statement {
    sid = "TagAndDescribe"
    actions = [
      "ec2:CreateTags",
      "ec2:DescribeTags",
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
      "rds:AddTagsToResource",
      "rds:DescribeDBInstances",
    ]
    # Tag actions require resource-level "*" for the create-time APIs the
    # pipeline uses; the trust policy (hub-only) is the real boundary.
    resources = ["*"]
  }
}

resource "aws_iam_role" "tag_writer" {
  name                 = "${local.name}-tag-writer"
  assume_role_policy   = data.aws_iam_policy_document.trust.json
  max_session_duration = var.max_session_duration
  tags                 = var.tags
}

resource "aws_iam_role_policy" "tag_writer" {
  name   = "${local.name}-tag-writer"
  role   = aws_iam_role.tag_writer.id
  policy = data.aws_iam_policy_document.tagging.json
}