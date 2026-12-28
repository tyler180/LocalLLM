# Example: deploy the tag compliance pipeline in a central/security account.
#
# This example is for LOCAL VALIDATION ONLY (terraform init/validate/plan
# with mocked or absent credentials). Do not apply without reviewing the
# plan and confirming account IDs and role ARNs.

terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }

  # Local state for validation; switch to a backend (S3+DynamoDB, etc.)
  # for real deployments.
  backend "local" {}
}

provider "aws" {
  region = var.aws_region

  # Skip credential validation during local validate/plan checks.
  skip_credentials_validation = true
  skip_metadata_api_check     = true
  skip_requesting_account_id  = true

  default_tags {
    tags = {
      Project   = "tag-compliance-pipeline"
      ManagedBy = "terraform"
    }
  }
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "lambda_zip_path" {
  description = "Built Lambda package from `make build` in lambda/."
  type        = string
  default     = "../../../lambda/dist/tag-lambda.zip"
}

module "tag_compliance" {
  source = "../../modules/tag-compliance-pipeline"

  name_prefix = "tag-compliance-example"

  # Build the Go Lambda first: cd lambda && make build
  lambda_zip_path = var.lambda_zip_path

  # Enforced environment per source account. Replace with real account IDs.
  account_environments = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  required_tags = ["managedby", "createdby"]

  # Cross-account role assumed in member accounts. The role must exist in
  # each member account and trust this pipeline account.
  default_role_name = "tag-compliance-role"

  # Tighten to explicit ARNs in production:
  # cross_account_role_arns = [
  #   "arn:aws:iam::111111111111:role/tag-compliance-role",
  #   "arn:aws:iam::222222222222:role/tag-compliance-role",
  #   "arn:aws:iam::333333333333:role/tag-compliance-role",
  # ]

  batch_size          = 10
  maximum_concurrency = 5

  # Start in dry-run; the module sets TAG_DRY_RUN=true by default.
  # Flip the Lambda environment variable to "false" after review.

  tags = {
    Environment = "dev"
  }
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}