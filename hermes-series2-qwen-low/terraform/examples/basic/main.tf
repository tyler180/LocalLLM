# Concrete example: wire the tag-compliance module with a realistic
# multi-account setup. Deploy from the repository root after `make build`.

terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0, < 7.0"
    }
  }

  # Backend is intentionally local for this offline example. Switch to an
  # S3+Dyno/Lock backend for real use.
  backend "local" {
    path = "terraform.tfstate"
  }
}

provider "aws" {
  region = "us-east-1"

  default_tags {
    tags = {
      Project   = "tag-compliance"
      ManagedBy = "terraform"
    }
  }
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix = "tagcomp-dev"

  # Account -> environment mapping enforced by the pipeline.
  account_env_map = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  # Cross-account roles the Lambda may assume. In each target account,
  # create a role trusting the Lambda role ARN output below with a
  # tag-only policy (see README "Cross-account role trust policy").
  role_allowlist = {
    "333333333333" = "arn:aws:iam::333333333333:role/tag-compliance-tagger"
  }

  managed_by = "platform-team"

  # Safety first: evaluate and log, but do not write tags until reviewed.
  dry_run = true

  # Build the Lambda zip first: `make build` produces build/bootstrap.zip.
  lambda_package_path = "${path.root}/../../build/bootstrap.zip"

  max_concurrency            = 5
  batch_size                 = 10
  visibility_timeout_seconds = 300
  max_receive_count          = 5

  # Optional: point at an SNS topic for alarm notifications.
  # alarm_topic_arn = "arn:aws:sns:us-east-1:111111111111:platform-alerts"

  tags = {
    Environment = "dev"
    Owner       = "platform-team"
  }
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}

output "lambda_role_arn" {
  description = "Grant this role permission to assume the cross-account tagger roles."
  value       = module.tag_compliance.lambda_role_arn
}