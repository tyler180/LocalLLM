# Member-account tagging role: deployed ONCE per member account.
# Grants the pipeline Lambda's role the minimum needed to describe and tag
# resources in this account. Nothing else.
#
# Deploy with:
#   terraform apply -var="pipeline_role_arn=<module output lambda_role_arn>"

terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

variable "role_name" {
  description = "Name of the tagging role to create in this member account."
  type        = string
  default     = "TagPipelineTaggingRole"
}

variable "pipeline_role_arn" {
  description = "ARN of the pipeline Lambda execution role allowed to assume this role."
  type        = string
}

variable "trusted_pipeline_account" {
  description = "Optional account-ID condition on sts:AssumeRole (defense in depth)."
  type        = string
  default     = ""
}

variable "tags" {
  type    = map(string)
  default = {}
}

data "aws_iam_policy_document" "assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "AWS"
      identifiers = [var.pipeline_role_arn]
    }
    dynamic "condition" {
      for_each = var.trusted_pipeline_account != "" ? [1] : []
      content {
        test     = "StringEquals"
        variable = "aws:PrincipalArn"
        values   = [var.pipeline_role_arn]
      }
    }
  }
}

resource "aws_iam_role" "tagging" {
  name                 = var.role_name
  assume_role_policy   = data.aws_iam_policy_document.assume.json
  tags                 = var.tags
  max_session_duration = 3600
}

data "aws_iam_policy_document" "tagging" {
  statement {
    sid       = "DescribeAndTagEC2"
    actions   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
    resources = ["*"]
  }
  statement {
    sid = "DescribeAndTagRDS"
    actions = [
      "rds:DescribeDBInstances",
      "rds:ListTagsForResource",
      "rds:AddTagsToResource",
    ]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "tagging" {
  name   = "${var.role_name}-policy"
  role   = aws_iam_role.tagging.id
  policy = data.aws_iam_policy_document.tagging.json
}

output "role_arn" {
  description = "Add this ARN to the pipeline's cross_account_role_arns allowlist."
  value       = aws_iam_role.tagging.arn
}