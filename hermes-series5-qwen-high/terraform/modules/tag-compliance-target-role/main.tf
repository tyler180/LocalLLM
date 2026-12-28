terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0.0"
    }
  }
}

variable "role_name" {
  description = "Name of the cross-account role created in the member account."
  type        = string
  default     = "TagComplianceTargetRole"
}

variable "pipeline_account_ids" {
  description = "Account IDs allowed to assume this role (the tag compliance pipeline account)."
  type        = list(string)

  validation {
    condition     = length(var.pipeline_account_ids) > 0
    error_message = "At least one pipeline account is required."
  }
}

variable "external_id" {
  description = "Optional external id required when assuming the role (confused-deputy protection)."
  type        = string
  default     = null
}

variable "tags" {
  description = "Tags applied to the role."
  type        = map(string)
  default     = {}
}

data "aws_iam_policy_document" "assume" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole"]

    principals {
      type        = "AWS"
      identifiers = [for acct in var.pipeline_account_ids : "arn:aws:iam::${acct}:root"]
    }

    dynamic "condition" {
      for_each = var.external_id != null ? [1] : []
      content {
        test     = "StringEquals"
        variable = "sts:ExternalId"
        values   = [var.external_id]
      }
    }
  }
}

resource "aws_iam_role" "target" {
  name                 = var.role_name
  assume_role_policy   = data.aws_iam_policy_document.assume.json
  tags                 = var.tags
  max_session_duration = 3600
}

# Least privilege: read tags to evaluate policy, add tags to remediate.
# EC2/RDS tagging APIs do not support resource-level permissions, so the
# trust policy (who may assume) plus the pipeline's code-level account
# allowlist are the blast-radius controls.
data "aws_iam_policy_document" "tagging" {
  statement {
    sid       = "ReadTags"
    effect    = "Allow"
    actions   = ["ec2:DescribeInstances", "ec2:DescribeVolumes"]
    resources = ["*"]
  }

  statement {
    sid     = "ApplyTags"
    effect  = "Allow"
    actions = ["ec2:CreateTags", "rds:AddTagsToResource", "rds:ListTagsForResource"]
    # NOTE: EC2 CreateTags and RDS AddTagsToResource do not support
    # resource-level permissions, and condition keys on tag *values* are
    # not available for these calls. Blast-radius control therefore comes
    # from (1) the trust policy above (only the pipeline account may
    # assume this role) and (2) the pipeline's code-level account and
    # role allowlists. If you need value-level enforcement, wrap this
    # role's permissions behind an internal API instead.
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "tagging" {
  name   = "${var.role_name}-tagging"
  role   = aws_iam_role.target.id
  policy = data.aws_iam_policy_document.tagging.json
}

output "role_arn" {
  description = "ARN of the cross-account target role."
  value       = aws_iam_role.target.arn
}

output "role_name" {
  description = "Name of the cross-account target role."
  value       = aws_iam_role.target.name
}
