terraform {
  required_version = ">= 1.5"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

# Deploy this in each target account. It creates the role the handler
# Lambda assumes to tag resources in this account. The trust policy allows
# only the handler Lambda execution role, and the permissions policy is
# limited to describing and tagging EC2/RDS resources.

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "handler_lambda_role_arn" {
  description = "ARN of the handler Lambda execution role (output lambda_role_arn of the handler example)."
  type        = string
}

variable "role_name" {
  type    = string
  default = "TagComplianceReader"
}

provider "aws" {
  region = var.aws_region
}

resource "aws_iam_role" "tag_compliance_reader" {
  name = var.role_name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = var.handler_lambda_role_arn }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "tag_compliance_reader" {
  name = "${var.role_name}Policy"
  role = aws_iam_role.tag_compliance_reader.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Action = [
        "ec2:DescribeInstances",
        "ec2:DescribeVolumes",
        "ec2:CreateTags",
        "rds:DescribeDBInstances",
        "rds:AddTagsToResource",
      ]
      Resource = "*"
    }]
  })
}

output "role_arn" {
  description = "Add this ARN to role_arn_by_account in the handler module for this account."
  value       = aws_iam_role.tag_compliance_reader.arn
}
