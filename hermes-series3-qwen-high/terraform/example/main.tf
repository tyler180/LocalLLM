# Concrete example: a three-account layout.
#
#   111111111111  pipeline account (queue, Lambda, EventBridge rule)
#   222222222222  prod member account   (enforced environment = prod)
#   333333333333  dev member account    (enforced environment = dev)
#
# Replace the account IDs with your own. The member-role resources below are
# shown inline for a single-region demo; in a real org you would apply the
# member-role module per member account with a provider alias:
#
#   provider "aws" {
#     alias  = "member"
#     assume_role { role_arn = module.member_role.role_arn }
#   }

terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
  # In a real deployment, assume a bootstrap role in the pipeline account:
  # assume_role { role_arn = "arn:aws:iam::111111111111:role/TerraformDeploy" }
}

locals {
  pipeline_account = "111111111111"
  prod_account     = "222222222222"
  dev_account      = "333333333333"
}

# Member role in the prod account (demo: created with the default provider;
# use a provider alias in production).
module "prod_member_role" {
  source = "../modules/member-role"

  name              = "tag-pipeline-member"
  trust_account_ids = [local.pipeline_account]
  regions           = ["us-east-1", "eu-west-1"]
}

# Member role in the dev account.
module "dev_member_role" {
  source = "../modules/member-role"

  name              = "tag-pipeline-member"
  trust_account_ids = [local.pipeline_account]
  regions           = ["us-east-1"]
}

# The pipeline itself.
module "tag_pipeline" {
  source = "../modules/tag-pipeline"

  name                = "tag-compliance"
  pipeline_account_id = local.pipeline_account

  account_environments = {
    (local.prod_account) = "prod"
    (local.dev_account)  = "dev"
  }

  cross_account_role_arns = {
    (local.prod_account) = module.prod_member_role.role_arn
    (local.dev_account)  = module.dev_member_role.role_arn
  }

  managed_by = "platform-team"
  dry_run    = true # flip to false only after reviewing dry-run logs
  regions    = ["us-east-1", "eu-west-1"]

  # Produced by: build/build.sh (from the repository root).
  lambda_package_path = "../../build/tag-compliance-lambda.zip"

  # Deliver events produced in these accounts (the pipeline account itself
  # plus the org management account when using an OrganizationTrail).
  event_source_accounts = [local.pipeline_account, local.prod_account, local.dev_account]

  dlq_max_receive_count = 5

  tags = {
    Project     = "tag-compliance"
    Environment = "dev"
  }
}

output "queue_url" {
  value = module.tag_pipeline.queue_url
}

output "dlq_url" {
  value = module.tag_pipeline.dlq_url
}

output "member_role_arn_prod" {
  value = module.prod_member_role.role_arn
}

output "member_role_arn_dev" {
  value = module.dev_member_role.role_arn
}