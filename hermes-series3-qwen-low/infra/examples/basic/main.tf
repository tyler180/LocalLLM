# Concrete example wiring the reusable module for a three-account setup:
#   111111111111 = pipeline home (dev)
#   222222222222 = qa workload account
#   333333333333 = prod workload account
#
# Local-only sanity check (no AWS contact):
#   terraform init -backend=false
#   terraform validate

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
  # Assume this is applied from the home account's admin/CI role.
}

module "tag_compliance" {
  source = "../../modules/tag-compliance-pipeline"

  name_prefix     = "tagcompliance"
  home_account_id = "111111111111"

  environment_account_map = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  managed_by_value = "platform-team"

  # Each member account must contain a role at this ARN trusting the Lambda
  # role output below, with the external ID condition:
  #
  #   Resource: arn:aws:iam::222222222222:role/tag-compliance-role
  #   Principal: AWS: arn:aws:iam::111111111111:role/tagcompliance-lambda-role
  #   Condition: StringEquals sts:ExternalId = <external id>
  #   Permissions: ec2:CreateTags/Describe*, rds:AddTagsToResource/ListTags*
  cross_account_role_arn_pattern = "arn:aws:iam::%s:role/tag-compliance-role"
  cross_account_external_id      = "change-me-to-a-unique-secret"

  # Ship dry-run first; flip to false after reviewing planned-tag logs.
  dry_run         = true
  max_concurrency = 5

  # Built by scripts/build.sh (or `make build`).
  lambda_package_path = "${path.root}/../../build/tag-compliance-lambda.zip"

  log_retention_days = 30
  max_receive_count  = 5
  batch_size         = 10
  alarm_email        = "" # set to an on-call distribution list

  tags = {
    ManagedBy = "platform-team"
    Project   = "tag-compliance"
  }
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}

output "lambda_role_arn" {
  description = "Paste into member-account role trust policies."
  value       = module.tag_compliance.lambda_role_arn
}
