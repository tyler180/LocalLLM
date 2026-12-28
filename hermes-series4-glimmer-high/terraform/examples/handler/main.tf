terraform {
  required_version = ">= 1.5"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

# Concrete example: handler account 111111111111, target accounts
# 222222222222 (qa) and 333333333333 (prod), dry-run on.
# Build the Lambda artifact first: scripts/build.sh
# This example uses a local backend intentionally for demonstration;
# configure a remote backend before any real deployment.

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "lambda_artifact_path" {
  type    = string
  default = "../../../dist/tag-compliance.zip"
}

provider "aws" {
  region = var.aws_region
}

module "tag_compliance" {
  source = "../../module"

  name_prefix          = "tag-compliance"
  handler_account_id   = "111111111111"
  lambda_artifact_path = var.lambda_artifact_path
  dry_run              = true
  managed_by           = "tag-compliance-pipeline"
  sqs_batch_size       = 10
  max_receive_count    = 5
  alarm_enabled        = true
  alarm_sns_topic_arn  = ""

  environment_by_account = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  role_arn_by_account = {
    "222222222222" = "arn:aws:iam::222222222222:role/TagComplianceReader"
    "333333333333" = "arn:aws:iam::333333333333:role/TagComplianceReader"
  }
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}

output "lambda_function_name" {
  value = module.tag_compliance.lambda_function_name
}

output "lambda_role_arn" {
  description = "Use as the trusted principal when creating TagComplianceReader in the target accounts."
  value       = module.tag_compliance.lambda_role_arn
}
