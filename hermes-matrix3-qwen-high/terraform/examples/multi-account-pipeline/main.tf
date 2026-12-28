# Concrete multi-account example.
#
# This root module deploys the CENTRAL pipeline stack into the pipeline
# account (111111111111 in the example below). Member accounts deploy
# ../member (which uses modules/member-events) and point at the queue ARN
# output.
#
# Local-only usage: terraform init -backend=false && terraform validate.
# Deployment requires real AWS credentials and an S3/GitOps backend; see
# README.md "Deployment".

terraform {
  required_version = ">= 1.5"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
    archive = {
      source  = "hashicorp/archive"
      version = ">= 2.4"
    }
  }

  # Uncomment for real deployments:
  # backend "s3" {
  #   bucket = "my-tfstate-bucket"
  #   key    = "tag-pipeline/pipeline/terraform.tfstate"
  #   region = "us-east-1"
  # }
}

provider "aws" {
  region = var.aws_region

  # Least-privilege guardrails: never assume an admin profile by accident.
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

variable "pipeline_account_id" {
  description = "Account ID this stack runs in."
  type        = string
  default     = "111111111111"
}

variable "member_account_ids" {
  description = "Member accounts whose events are forwarded here."
  type        = list(string)
  default     = ["222222222222", "333333333333"]
}

variable "cross_account_role_arns" {
  description = "Member tagging role ARNs the Lambda may assume."
  type        = list(string)
  default = [
    "arn:aws:iam::222222222222:role/TagComplianceRole",
    "arn:aws:iam::333333333333:role/TagComplianceRole",
  ]
}

variable "lambda_package_path" {
  description = "Lambda zip built by scripts/build-lambda.sh."
  type        = string
  default     = "../../dist/tag-compliance-lambda.zip"
}

locals {
  policy = {
    pipeline_account_id = var.pipeline_account_id
    # Dry-run by default: the pipeline plans and logs but never writes tags
    # until an operator flips this to false after a review period.
    dry_run            = true
    required_tags      = ["managedby", "createdby"]
    default_managed_by = "tag-compliance-pipeline"
    account_mappings = {
      "111111111111" = { environment = "dev" }
      "222222222222" = { environment = "qa" }
      "333333333333" = { environment = "prod" }
    }
    cross_account_role_arns = var.cross_account_role_arns
  }
}

module "tag_pipeline" {
  source = "../../modules/tag-pipeline"

  name                = "tag-compliance"
  policy_json         = jsonencode(local.policy)
  lambda_package_path = var.lambda_package_path
  lambda_source_hash  = fileexists(var.lambda_package_path) ? filemd5(var.lambda_package_path) : "missing-zip-build-first"

  member_account_ids      = var.member_account_ids
  cross_account_role_arns = var.cross_account_role_arns
  maximum_concurrency     = 5
  batch_size              = 10
  queue_max_receive_count = 4

  tags = {
    Environment = "dev"
  }
}

output "queue_arn" {
  value = module.tag_pipeline.queue_arn
}

output "dead_letter_queue_arn" {
  value = module.tag_pipeline.dead_letter_queue_arn
}

output "lambda_function_name" {
  value = module.tag_pipeline.lambda_function_name
}
