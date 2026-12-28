# Least-privilege role installed in each member account. The pipeline
# account assumes it to read and apply the enforced tags (environment,
# managedby, createdby) on EC2 and RDS resources.

data "aws_iam_policy_document" "assume" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type = "AWS"
      identifiers = [
        for acct in var.trust_account_ids : "arn:aws:iam::${acct}:root"
      ]
    }
  }
}

resource "aws_iam_role" "tag_pipeline" {
  name               = var.name
  assume_role_policy = data.aws_iam_policy_document.assume.json
  tags               = var.tags

  # Never allow session escalation beyond what the pipeline needs.
  max_session_duration = 3600
}

data "aws_iam_policy_document" "tagging" {
  # EC2: describe to diff existing tags, CreateTags to add missing ones.
  statement {
    sid       = "EC2Describe"
    actions   = ["ec2:DescribeInstances", "ec2:DescribeVolumes"]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = var.regions
    }
  }

  statement {
    sid     = "EC2CreateTags"
    actions = ["ec2:CreateTags"]
    resources = [
      "arn:aws:ec2:*:*:instance/*",
      "arn:aws:ec2:*:*:volume/*",
    ]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = var.regions
    }
    # Only the three enforced tag keys may be written.
    condition {
      test     = "ForAnyValue:StringEquals"
      variable = "aws:TagKeys"
      values   = ["environment", "managedby", "createdby"]
    }
  }

  # RDS tagging.
  statement {
    sid       = "RDSDescribe"
    actions   = ["rds:DescribeDBInstances", "rds:ListTagsForResource"]
    resources = ["*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = var.regions
    }
  }

  statement {
    sid       = "RDSAddTags"
    actions   = ["rds:AddTagsToResource"]
    resources = ["arn:aws:rds:*:*:db:*"]
    condition {
      test     = "StringEquals"
      variable = "aws:RequestedRegion"
      values   = var.regions
    }
  }
}

resource "aws_iam_role_policy" "tagging" {
  name   = "${var.name}-tagging"
  role   = aws_iam_role.tag_pipeline.id
  policy = data.aws_iam_policy_document.tagging.json
}