# Concrete example: central account owns EventBridge, SQS and Lambda.
# Source accounts are 111111111111 (dev), 222222222222 (qa) and
# 333333333333 (prod). These are placeholder IDs - replace with real ones.
# Build the Lambda zip first:
#   ./scripts/build.sh
# Then (from this directory):
#   terraform init
#   terraform plan -var-file=... (or -var for each variable below)
# The example does NOT create cross-account roles. After the central stack
# is applied, run a second Terraform configuration in each source account
# with create_cross_account_roles = true (see README).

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
  region = var.aws_region
  # No credentials are configured in code; use the standard AWS chain
  # (environment, shared config, or assumed role) for the central account.
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "central_account_id" {
  type        = string
  description = "Account that owns the EventBridge rule, SQS and Lambda."
}

variable "alarm_topic_arn" {
  type        = string
  default     = ""
  description = "Optional SNS topic ARN for alarms."
}

module "tag_compliance" {
  source = "../../terraform/modules/tag-compliance"

  name_prefix        = "tag-compliance"
  central_account_id = var.central_account_id
  source_account_ids = ["111111111111", "222222222222", "333333333333"]

  account_environment_map = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  cross_account_roles = {
    "111111111111" = "TagComplianceRole"
    "222222222222" = "TagComplianceRole"
    "333333333333" = "TagComplianceRole"
  }

  lambda_zip_path = "${path.module}/../../dist/tag-compliance.zip"
  dry_run         = true
  managed_by      = "tag-compliance"

  alarm_actions = var.alarm_topic_arn == "" ? [] : [var.alarm_topic_arn]

  tags = {
    Name      = "tag-compliance"
    ManagedBy = "tag-compliance"
  }
}

output "queue_arn" {
  value = module.tag_compliance.queue_arn
}

output "dlq_arn" {
  value = module.tag_compliance.dlq_arn
}

output "lambda_function_name" {
  value = module.tag_compliance.lambda_function_name
}
