# Concrete example deployment of the tag-compliance pipeline.
#
# This root module wires the reusable tag-pipeline module with example values:
# a dev account, a prod account, and one allowlisted cross-account tagging role.
#
# NOTE: `terraform init -backend=false && terraform validate` works offline
# once a Lambda package exists at the path below (run `make build` from the
# repo root, or create a placeholder zip). An actual `terraform apply`
# requires AWS credentials and was intentionally NOT performed here.

terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }

  # Example state backend; choose your own. Left unconfigured so
  # `terraform init -backend=false` succeeds without credentials.
  backend "s3" {
    bucket = "example-tf-state-bucket"
    key    = "tag-compliance-pipeline/example/terraform.tfstate"
    region = "us-east-1"
  }
}

provider "aws" {
  region = var.aws_region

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

module "tag_pipeline" {
  source = "../../modules/tag-pipeline"

  name                   = "tagpipe-example"
  environment            = "prod"
  lambda_function_name   = "tag-compliance-processor"
  lambda_package_path    = "${path.module}/../../../dist/tag-processor.zip"
  lambda_architecture    = "arm64"
  lambda_memory_mb       = 256
  lambda_timeout_seconds = 60

  # Example account -> environment mappings. Replace with real account IDs.
  environment_by_account = {
    "111122223333" = "dev"
    "444455556666" = "prod"
  }

  # Cross-account role the pipeline may assume to tag resources it does not
  # own. The role must exist in the target account and trust this account.
  allowed_assumed_role_arns = [
    "arn:aws:iam::999999999999:role/cross-account-tagger",
  ]

  required_tags     = ["team"]
  default_managedby = "platform-team"
  dry_run           = true # flip to false only after reviewing dry-run logs
  max_concurrency   = 5

  event_pattern_account_ids = ["111122223333", "444455556666"]

  tags = {
    Owner = "platform-team"
  }
}

output "queue_url" {
  value = module.tag_pipeline.queue_url
}

output "dlq_url" {
  value = module.tag_pipeline.dlq_url
}

output "lambda_role_arn" {
  description = "Grant this role sts:AssumeRole trust in target accounts."
  value       = module.tag_pipeline.lambda_role_arn
}