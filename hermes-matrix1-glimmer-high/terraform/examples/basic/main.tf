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
}

# Central (tagging) account deployment. dry_run defaults to true in the
# module; flip it only after dry-run logs show the expected tags.
#
# Build the Lambda zip first (from the repo root):
#   scripts/build.sh
# then: terraform init && terraform plan && terraform apply
#
# Workload accounts each need the cross-account role (second module
# below) deployed in their own account with their own provider/backend,
# and CloudTrail enabled there so API events reach EventBridge.
module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix     = "tag-compliance"
  dry_run         = true
  managed_by      = "tag-compliance"
  lambda_zip_path = "${path.module}/../../../build/tag-compliance.zip"

  source_account_ids = [
    "111111111111", # dev
    "222222222222", # qa
    "333333333333", # prod
  ]

  account_environments = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  trusted_roles = {
    "111111111111" = "arn:aws:iam::111111111111:role/TagCompliance"
    "222222222222" = "arn:aws:iam::222222222222:role/TagCompliance"
    "333333333333" = "arn:aws:iam::333333333333:role/TagCompliance"
  }

  max_receive_count = 3
  batch_size        = 10
}

# Example cross-account role. In a real multi-account setup this is
# deployed once per workload account (separate state/provider), with
# central_role_arn pointing at the Lambda role created above.
module "workload_role_dev" {
  source = "../../modules/cross-account-role"

  role_name          = "TagCompliance"
  central_account_id = "444444444444"
  central_role_arn   = module.tag_compliance.lambda_role_arn
}

output "lambda_function_name" {
  value = module.tag_compliance.lambda_function_name
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}

output "workload_role_arn" {
  value = module.workload_role_dev.role_arn
}
