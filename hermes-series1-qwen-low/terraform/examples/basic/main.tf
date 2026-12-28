# Concrete example: deploy the tag compliance pipeline in the "security"
# (home) account with dry-run enabled, governing two member accounts.
#
# Prereq: build the Lambda zip first (from the repo root):
#   make package
#
# Member accounts must deploy arn:aws:iam::<member>:role/TagComplianceRole
# trusting this home account (see README: Member account setup) and its ARN
# must appear in role_allowlist.

terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
  # No credentials are read by this repo's checks; deployment happens only
  # when an operator runs terraform apply with their own profile.
}

module "tag_compliance" {
  source = "../../modules/tag-compliance-pipeline"

  name                = "tag-compliance"
  dry_run             = true
  lambda_zip_path     = "../../../build/tag-compliance.zip"
  lambda_architecture = "arm64"

  account_env_map = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  managed_by_default = "platform-engineering"

  role_allowlist = [
    "arn:aws:iam::111111111111:role/TagComplianceRole",
    "arn:aws:iam::222222222222:role/TagComplianceRole",
    "arn:aws:iam::333333333333:role/TagComplianceRole",
  ]

  max_concurrency      = 5
  reserved_concurrency = 5
  max_receive_count    = 4

  alarm_sns_topic_arn = null # wire your on-call topic here

  tags = {
    Environment = "security"
    Project     = "tag-compliance"
  }
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}
