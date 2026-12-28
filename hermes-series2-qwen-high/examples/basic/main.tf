# Concrete example: deploy the tag compliance pipeline in the audit account
# and create the cross-account tagging role that member accounts trust.
#
# In a real multi-account deployment you would:
#   1. apply this configuration in the audit/central account (pipeline stack)
#   2. for each member account, apply modules/tagging-role with that account
#      as the provider target and the audit account id in trust_account_ids
#   3. feed each member role ARN into var.account_roles below
#
# This example keeps everything in one account so it can be validated and
# applied without OrganizationAccountAccessRole bootstrapping.

terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0, < 7.0"
    }
  }
}

provider "aws" {
  region = var.region

  # Never store credentials in this repository. The provider picks up the
  # standard chain (environment, shared config, SSO, instance/task role).
}

variable "region" {
  description = "Deployment region for the pipeline stack."
  type        = string
  default     = "us-east-1"
}

variable "audit_account_id" {
  description = "Account id that runs the pipeline (also the account trusted to assume the tagging role in this example)."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.audit_account_id))
    error_message = "audit_account_id must be a 12-digit AWS account id."
  }
}

variable "member_account_ids" {
  description = "Member accounts whose resources get tagged. Each gets a tagging role created below (same-account example)."
  type        = list(string)
  default     = []

  validation {
    condition = alltrue([
      for id in var.member_account_ids : can(regex("^[0-9]{12}$", id))
    ])
    error_message = "Every member account id must be 12 digits."
  }
}

variable "dry_run" {
  description = "Keep true until you have reviewed a week of dry-run logs."
  type        = bool
  default     = true
}

locals {
  name = "tag-compliance"

  # Account -> environment mapping enforced by the pipeline. Accounts not
  # listed here are skipped entirely.
  account_environments = merge(
    { (var.audit_account_id) = "dev" },
    { for i, id in var.member_account_ids : id => (i == 0 ? "qa" : "prod") },
  )

  # Cross-account roles: one tagging role per member account. In this
  # single-account example they all live here; in production each would be
  # created in the member account via a provider alias.
  account_roles = {
    for id in var.member_account_ids : id => module.tagger_role[id].role_arn
  }
}

# ---------------------------------------------------------------------------
# One tagging role per member account (example: created in the same account).
# ---------------------------------------------------------------------------

module "tagger_role" {
  source   = "../../modules/tagging-role"
  for_each = toset(var.member_account_ids)

  name              = "${local.name}-tagger-${each.value}"
  trust_account_ids = [var.audit_account_id]
  external_id       = "tag-compliance-${each.value}"
  trusted_regions   = [var.region]

  tags = {
    Project     = local.name
    managedby   = local.name
    environment = local.account_environments[each.value]
  }
}

# ---------------------------------------------------------------------------
# The pipeline itself.
# ---------------------------------------------------------------------------

module "pipeline" {
  source = "../../modules/tag-pipeline"

  name                 = local.name
  managed_by           = local.name
  dry_run              = var.dry_run
  account_environments = local.account_environments
  account_roles        = local.account_roles

  allowed_role_patterns = ["arn:aws:iam::*:role/${local.name}-tagger-*"]

  # Build the zip first: ./scripts/build.sh
  lambda_filename = "${path.module}/../../dist/tag-compliance-lambda.zip"

  # Alarm notifications (create a topic or point at an existing one).
  # alarm_sns_topic_arn = aws_sns_topic.arn

  tags = {
    Project   = local.name
    managedby = local.name
  }
}

output "queue_url" {
  value = module.pipeline.queue_url
}

output "dlq_url" {
  value = module.pipeline.dlq_url
}

output "lambda_function_name" {
  value = module.pipeline.lambda_function_name
}

output "tagger_role_arns" {
  value = { for id, m in module.tagger_role : id => m.role_arn }
}