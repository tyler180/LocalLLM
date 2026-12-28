terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "aws"
      version = "~> 5.0"
    }
  }
  # No backend configured: use -backend=false for offline validation.
  # Configure a remote backend before any real deployment.
}

provider "aws" {
  region = "us-east-1"
}

module "tag_pipeline" {
  source = "../../modules/tag-pipeline"

  name       = "tag-compliance"
  aws_region = "us-east-1"

  account_env_map = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }
  allowlisted_role_arns = [
    "arn:aws:iam::111111111111:role/TagComplianceRole",
    "arn:aws:iam::222222222222:role/TagComplianceRole",
    "arn:aws:iam::333333333333:role/TagComplianceRole",
  ]
  role_arns = {
    "111111111111" = "arn:aws:iam::111111111111:role/TagComplianceRole"
    "222222222222" = "arn:aws:iam::222222222222:role/TagComplianceRole"
    "333333333333" = "arn:aws:iam::333333333333:role/TagComplianceRole"
  }
  dry_run = true
}
