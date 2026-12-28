# ---------------------------------------------------------------------------
# IAM: least-privilege member-account assume role.
#
# The Lambda execution role is created by the caller (see
# examples/single-account) to avoid a circular dependency: the module's
# event source mapping needs the Lambda ARN, and the Lambda needs a role.
#
# Member-account role: each member account deploys an equivalent role (this
# module can be used there too) trusting the pipeline account. The pipeline
# additionally enforces a role-name allowlist in code.
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "member_trust" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "AWS"
      identifiers = ["arn:aws:iam::${var.pipeline_account_id}:root"]
    }
    condition {
      test     = "StringLike"
      variable = "sts:RoleSessionName"
      # Optional hardening: pin session name prefix; remove if unused.
      values = ["tag-enforcer-*"]
    }
  }
}

data "aws_iam_policy_document" "member_policy" {
  statement {
    sid = "TagEC2"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
      "ec2:CreateTags",
    ]
    resources = ["*"]
  }

  statement {
    sid = "TagRDS"
    actions = [
      "rds:ListTagsForResource",
      "rds:AddTagsToResource",
      "rds:DescribeDBInstances",
    ]
    resources = ["*"]
  }
}

resource "aws_iam_role" "member" {
  name               = var.assume_role_name
  assume_role_policy = data.aws_iam_policy_document.member_trust.json
  tags               = var.tags
}

resource "aws_iam_role_policy" "member" {
  name   = "${var.name}-member-policy"
  role   = aws_iam_role.member.id
  policy = data.aws_iam_policy_document.member_policy.json
}