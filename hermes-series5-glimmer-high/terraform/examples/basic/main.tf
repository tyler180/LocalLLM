terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
}

# Example: one central account (999988887777) hosting the queue + Lambda,
# and one source account (111122223333) whose EC2/RDS creation events are
# forwarded. Replace the IDs, build the Lambda zip first, then:
#
#   terraform init -backend=false
#   terraform validate
#
# For a real deployment this example needs two provider configurations
# (one per account) and a two-phase apply, because the central queue
# policy needs the source rule ARNs and the source role trusts the
# central Lambda role. See README.md "Deployment" for the sequence.
# This file is a runnable single-config illustration of the wiring; the
# modules are the reusable pieces.
provider "aws" {
  region = "us-east-1"
}

variable "central_account_id" {
  type    = string
  default = "999988887777"
}

variable "source_account_id" {
  type    = string
  default = "111122223333"
}

variable "lambda_zip_path" {
  type    = string
  default = "../../build/tag-compliance.zip"
}

module "central" {
  source = "../../modules/central"

  lambda_zip_path = var.lambda_zip_path
  dry_run         = true
  managed_by      = "tag-compliance"

  account_environment_map = {
    (var.source_account_id) = "dev"
  }
  cross_account_roles = {
    (var.source_account_id) = "arn:aws:iam::${var.source_account_id}:role/TagComplianceRole"
  }
  source_account_ids = [var.source_account_id]
  # Populated on the second apply, once the source module reports rule ARNs.
  source_rule_arns = []
}

module "source" {
  source = "../../modules/source"

  central_account_id      = var.central_account_id
  central_queue_arn       = module.central.queue_arn
  central_lambda_role_arn = module.central.lambda_role_arn
}

output "queue_url" {
  value = module.central.queue_url
}

output "dlq_url" {
  value = module.central.dlq_url
}

output "lambda_function_name" {
  value = module.central.lambda_function_name
}

output "source_role_arn" {
  value = module.source.role_arn
}

output "source_event_rule_arns" {
  value = module.source.event_rule_arns
}
