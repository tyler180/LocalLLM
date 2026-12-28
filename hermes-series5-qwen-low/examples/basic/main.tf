# Concrete example: wire the reusable module with a realistic configuration.
#
# This example is intentionally offline-safe: it pins providers and uses
# variable defaults so `terraform init -backend=false && terraform validate`
# works without any AWS credentials. Nothing here is applied by this project.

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
  region = var.aws_region

  # Safe for offline validate; real deployments rely on the ambient credential
  # chain (IAM role / SSO), never static keys.
  skip_credentials_validation = true
  skip_requesting_account_id  = true
  skip_metadata_api_check     = true
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "lambda_zip_path" {
  description = "Build with `make build` first (produces dist/bootstrap)."
  type        = string
  default     = "../../dist/bootstrap"
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix     = "tagpipe-example"
  lambda_zip_path = var.lambda_zip_path
  dry_run         = true # ship in dry-run; flip per-account after review

  # Source accounts observed in CloudTrail events, mapped to environments.
  account_env = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  # Cross-account roles the pipeline may assume (must exist in each account
  # with a trust policy allowing the pipeline account).
  role_allowlist = {
    "111111111111" = { role_name = "TagComplianceRole" }
    "222222222222" = { role_name = "TagComplianceRole" }
    "333333333333" = {
      role_name   = "TagComplianceRole"
      external_id = "example-external-id-123"
    }
  }

  required_tags     = ["managedby", "createdby"]
  managedby_default = "tag-compliance"

  batch_size            = 10
  maximum_concurrency   = 5
  dlq_max_receive_count = 5

  tags = {
    Project     = "tag-compliance"
    Environment = "management"
    ManagedBy   = "terraform"
  }
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}