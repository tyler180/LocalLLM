# Trust policy template for the TagEnforcementRole deployed INSIDE each
# target (dev/qa/prod) account. Replace <PIPELINE-ACCOUNT-ID> and
# <LAMBDA-ROLE-NAME> with the module outputs, then apply in the target
# account. The role grants the pipeline permission to read/add tags there.

data "aws_iam_policy_document" "enforce_assume" {
  statement {
    effect = "Allow"
    principals {
      type        = "AWS"
      identifiers = ["arn:aws:iam::<PIPELINE-ACCOUNT-ID>:role/<LAMBDA-ROLE-NAME>"]
    }
    actions = ["sts:AssumeRole"]
  }
}

resource "aws_iam_role" "tag_enforcement" {
  name               = "TagEnforcementRole"
  assume_role_policy = data.aws_iam_policy_document.enforce_assume.json
}

data "aws_iam_policy_document" "enforce" {
  statement {
    sid       = "Ec2Tagging"
    effect    = "Allow"
    actions   = ["ec2:CreateTags", "ec2:DescribeTags"]
    resources = ["*"]
  }

  statement {
    sid       = "RdsTagging"
    effect    = "Allow"
    actions   = ["rds:AddTagsToResource", "rds:ListTagsForResource"]
    resources = ["arn:aws:rds:*:*:db:*"]
  }
}

resource "aws_iam_role_policy" "tag_enforcement" {
  name   = "tag-enforcement"
  role   = aws_iam_role.tag_enforcement.id
  policy = data.aws_iam_policy_document.enforce.json
}

output "enforcement_role_arn" {
  value = aws_iam_role.tag_enforcement.arn
}