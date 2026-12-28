# Member-account stack: deploys modules/member-events into ONE member
# account. Run once per member account with that account's credentials.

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
}

variable "aws_region" {
  type    = string
  default = "eu-west-1"
}

variable "pipeline_queue_arn" {
  description = "Central pipeline queue ARN (output of the pipeline stack)."
  type        = string
}

variable "pipeline_account_id" {
  description = "Account ID of the pipeline account."
  type        = string
}

variable "name" {
  type    = string
  default = "tag-compliance-member"
}

module "member_events" {
  source = "../../modules/member-events"

  name                = var.name
  pipeline_queue_arn  = var.pipeline_queue_arn
  pipeline_account_id = var.pipeline_account_id
  tagging_role_name   = "TagComplianceRole"
}

output "tagging_role_arn" {
  description = "Add this ARN to the pipeline policy's cross_account_role_arns allowlist."
  value       = module.member_events.tagging_role_arn
}
