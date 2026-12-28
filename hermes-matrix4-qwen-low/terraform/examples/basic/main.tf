# Concrete example: deploy the tag compliance pipeline from the security
# (audit) account, enforcing tags in three member accounts.

terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }

  # Uncomment for real use with remote state:
  # backend "s3" {
  #   bucket = "my-tfstate-bucket"
  #   key    = "tag-compliance/terraform.tfstate"
  #   region = "us-east-1"
  # }
}

provider "aws" {
  region = "us-east-1"
  # Assume the security-audit role in real deployments:
  # assume_role {
  #   role_arn = "arn:aws:iam::111111111111:role/OrganizationAccountAccessRole"
  # }
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  project       = "acme"
  environment   = "security"
  lambda_region = "us-east-1"

  # Start in audit-only mode. Flip to false only after reviewing logs.
  dry_run = true

  # dev / qa / prod account mappings.
  account_env_map = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  # Assumed-role ARNs permitted to trigger tagging.
  allowed_role_arns = [
    "arn:aws:sts::111111111111:assumed-role/PlatformDeployRole/deploy-session",
    "arn:aws:sts::333333333333:assumed-role/OrgAccountAccess/admin",
  ]

  required_tags      = ["environment", "managedby", "createdby"]
  managed_by_default = "unassigned"

  # Package the Go Lambda as a container image built by `make docker-build`.
  lambda_package_type = "Image"
  lambda_image_uri    = "111111111111.dkr.ecr.us-east-1.amazonaws.com/tag-enforcer:latest"

  # Ops wiring.
  alarm_email = "on-call@example.com" # or alarm_sns_topic_arn = "arn:aws:sns:..."

  tags = {
    ManagedBy = "security-team"
    Project   = "tag-compliance"
  }
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}

output "lambda_role_arn" {
  description = "Trust this ARN in each target account's TagEnforcementRole."
  value       = module.tag_compliance.lambda_role_arn
}