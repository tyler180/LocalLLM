terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
  # No backend is configured: this example is intentionally run with
  # `terraform init -backend=false` for validation. Configure a remote
  # backend before any real deployment.
}

provider "aws" {
  alias  = "central"
  region = var.central_region
}

provider "aws" {
  alias  = "dev"
  region = var.dev_region
}

provider "aws" {
  alias  = "qa"
  region = var.qa_region
}

provider "aws" {
  alias  = "prod"
  region = var.prod_region
}

locals {
  # The tagging role exists in each source account and trusts only the
  # central account. The Lambda assumes it (see central module) and
  # tags resources with its credentials, never with its own.
  source_accounts = {
    dev  = var.dev_account_id
    qa   = var.qa_account_id
    prod = var.prod_account_id
  }
  environment_account_map = {
    (var.dev_account_id)  = "dev"
    (var.qa_account_id)   = "qa"
    (var.prod_account_id) = "prod"
  }
  role_arns = {
    (var.dev_account_id)  = aws_iam_role.tagging_dev.arn
    (var.qa_account_id)   = aws_iam_role.tagging_qa.arn
    (var.prod_account_id) = aws_iam_role.tagging_prod.arn
  }
}

# --- Tagging roles in the source accounts ------------------------------
# Each role grants only the read/tag actions needed for the three event
# types, scoped to that account's resources (Resource "*": EC2/RDS tag
# APIs do not support resource-level conditions for CreateTags).
resource "aws_iam_role" "tagging_dev" {
  provider = aws.dev
  name     = "TagCompliance"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::${var.central_account_id}:root" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role" "tagging_qa" {
  provider = aws.qa
  name     = "TagCompliance"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::${var.central_account_id}:root" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role" "tagging_prod" {
  provider = aws.prod
  name     = "TagCompliance"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect    = "Allow"
      Principal = { AWS = "arn:aws:iam::${var.central_account_id}:root" }
      Action    = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "tagging_dev" {
  provider = aws.dev
  name     = "TagCompliance"
  role     = aws_iam_role.tagging_dev.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["rds:DescribeDBInstances", "rds:AddTagsToResource"]
        Resource = "*"
      }
    ]
  })
}

resource "aws_iam_role_policy" "tagging_qa" {
  provider = aws.qa
  name     = "TagCompliance"
  role     = aws_iam_role.tagging_qa.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["rds:DescribeDBInstances", "rds:AddTagsToResource"]
        Resource = "*"
      }
    ]
  })
}

resource "aws_iam_role_policy" "tagging_prod" {
  provider = aws.prod
  name     = "TagCompliance"
  role     = aws_iam_role.tagging_prod.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["rds:DescribeDBInstances", "rds:AddTagsToResource"]
        Resource = "*"
      }
    ]
  })
}

# --- Central queue + Lambda -------------------------------------------
module "central" {
  source = "../../modules/tag-compliance-central"

  providers = {
    aws = aws.central
  }

  central_account_id      = var.central_account_id
  source_account_ids      = values(local.source_accounts)
  environment_account_map = local.environment_account_map
  role_arns               = local.role_arns
  dry_run                 = var.dry_run
  lambda_zip_path         = var.lambda_zip_path
  alarm_actions           = var.alarm_actions
}

# --- EventBridge rules in each source account -------------------------
module "source_dev" {
  source = "../../modules/tag-compliance-source"

  providers = {
    aws = aws.dev
  }

  source_account_id = var.dev_account_id
  target_queue_arn  = module.central.queue_arn
}

module "source_qa" {
  source = "../../modules/tag-compliance-source"

  providers = {
    aws = aws.qa
  }

  source_account_id = var.qa_account_id
  target_queue_arn  = module.central.queue_arn
}

module "source_prod" {
  source = "../../modules/tag-compliance-source"

  providers = {
    aws = aws.prod
  }

  source_account_id = var.prod_account_id
  target_queue_arn  = module.central.queue_arn
}
