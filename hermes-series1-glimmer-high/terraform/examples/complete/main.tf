terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 6.0"
    }
  }
}

provider "aws" {
  region = var.aws_region
}

data "aws_caller_identity" "current" {}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix                = var.name_prefix
  lambda_zip_path            = var.lambda_zip_path
  dry_run                    = var.dry_run
  managed_by                 = var.managed_by
  account_env_mappings       = var.account_env_mappings
  allowed_accounts           = var.allowed_accounts
  cross_account_role_name    = var.cross_account_role_name
  max_concurrency            = var.max_concurrency
  batch_size                 = var.batch_size
  max_receive_count          = var.max_receive_count
  visibility_timeout_seconds = var.visibility_timeout_seconds
  alarm_actions              = var.alarm_actions
  tags                       = var.tags
}

# Demo cross-account role in THIS account. In a real deployment this role
# is created in each TARGET account, trusting the central account that runs
# the Lambda (Principal below is the account deploying this example, which
# for the demo is both central and target).
resource "aws_iam_role" "tag_compliance" {
  name = var.cross_account_role_name

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Principal = {
          AWS = "arn:aws:iam::${data.aws_caller_identity.current.account_id}:root"
        }
        Action = "sts:AssumeRole"
      },
    ]
  })

  tags = var.tags
}

resource "aws_iam_role_policy" "tag_compliance" {
  name = "${var.cross_account_role_name}-policy"
  role = aws_iam_role.tag_compliance.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect = "Allow"
        Action = [
          "ec2:DescribeInstances",
          "ec2:DescribeVolumes",
          "ec2:CreateTags",
          "rds:DescribeDBInstances",
          "rds:AddTagsToResource",
        ]
        Resource = "*"
      },
    ]
  })
}
