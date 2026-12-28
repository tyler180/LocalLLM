# Concrete example wiring the reusable tag-pipeline module for a fictional
# org: pipeline in the security account (111111111111), workloads in a dev
# account and a prod account, cross-account roles allowlisted per account.
#
# Before `terraform init`/`plan`:
#   make build            # produces build/tagger.zip
#
# NOTE: this example is for documentation; applying it requires real AWS
# credentials and would create billable resources.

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

module "tag_pipeline" {
  source = "../../modules/tag-pipeline"

  name_prefix      = "acme-tagpipe"
  aws_region       = "us-east-1"
  pipeline_account = "111111111111"

  # Configurable dev/qa/prod account mappings.
  account_environment = {
    "222222222222" = "dev"
    "333333333333" = "prod"
  }

  # Only these roles may be assumed; anything else is refused.
  cross_account_roles = {
    "222222222222" = "arn:aws:iam::222222222222:role/tag-pipeline-target"
    "333333333333" = "arn:aws:iam::333333333333:role/tag-pipeline-target"
  }

  managed_by      = "acme-platform"
  dry_run         = true # flip to false only after reviewing dry-run logs
  max_concurrency = 5
  allowed_regions = ["us-east-1", "us-west-2"]

  # Prebuilt artifact from `make build` at the repo root.
  lambda_zip_path = "${abspath(path.root)}/../../../build/tagger.zip"

  alarm_sns_topic_arn = "" # wire your on-call topic here
}

output "queue_url" {
  value = module.tag_pipeline.queue_url
}

output "dlq_url" {
  value = module.tag_pipeline.dlq_url
}