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
  type        = string
  default     = "TagCompliance"
  description = "Name of the role created in this (workload) account."
}

variable "central_role_arn" {
  type        = string
  description = "ARN of the central Lambda execution role allowed to assume this role. Only this principal can assume it."
}

variable "central_account_id" {
  type        = string
  description = "Account ID that owns central_role_arn; used for the aws:SourceAccount condition."
}

variable "tags" {
  type    = map(string)
  default = {}
}

locals {
  common_tags = merge(var.tags, { Name = var.role_name })
}

# Trust only the central Lambda role (with a SourceAccount guard so a
# same-named role in another account cannot assume it).
resource "aws_iam_role" "tagging" {
  name = var.role_name

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = var.central_role_arn }
      Action    = "sts:AssumeRole"
      Condition = {
        StringEquals = {
          "aws:SourceAccount" = var.central_account_id
        }
      }
    }]
  })

  tags = local.common_tags
}

# Tagging-only permissions. EC2 CreateTags and RDS tagging do not support
# resource-level scoping for the read actions, so Resource is "*"; the
# blast radius is bounded by the trust policy above and by the fact that
# the Lambda only ever calls these actions for resources named in
# CloudTrail events from the allowlisted account. See README.
resource "aws_iam_role_policy" "tagging" {
  name = "${var.role_name}-policy"
  role = aws_iam_role.tagging.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "ReadEC2ForTagging"
        Effect   = "Allow"
        Action   = ["ec2:DescribeInstances", "ec2:DescribeVolumes"]
        Resource = ["*"]
      },
      {
        Sid      = "TagEC2"
        Effect   = "Allow"
        Action   = ["ec2:CreateTags"]
        Resource = ["*"]
      },
      {
        Sid      = "ReadRDSForTagging"
        Effect   = "Allow"
        Action   = ["rds:DescribeDBInstances", "rds:ListTagsForResource"]
        Resource = ["*"]
      },
      {
        Sid      = "TagRDS"
        Effect   = "Allow"
        Action   = ["rds:AddTagsToResource"]
        Resource = ["*"]
      },
    ]
  })
}

output "role_arn" {
  value = aws_iam_role.tagging.arn
}

output "role_name" {
  value = aws_iam_role.tagging.name
}
