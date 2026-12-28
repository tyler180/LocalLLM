# Concrete example: three-account org (pipeline + dev + prod member accounts).
#
# This example is for documentation/validation only. It is NOT deployed as part
# of this project; running `terraform apply` here would contact AWS.
#
# Usage (requires real AWS credentials — do not run offline):
#   cd terraform/example
#   terraform init
#   terraform plan -var-file=example.tfvars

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
  region = var.region
  # Assume the org security tooling role in the pipeline account.
  assume_role {
    role_arn     = "arn:aws:iam::${var.pipeline_account_id}:role/OrganizationAccountAccessRole"
    session_name = "tag-pipeline-deploy"
  }
  default_tags {
    tags = {
      managedby = "terraform"
    }
  }
}

# Provider for deploying INTO the prod member account. In a real org you would
# keep member-account applies in a separate state/workspace; the alias is shown
# here to document the multi-account wiring.
provider "aws" {
  alias  = "prod_member"
  region = var.region
  assume_role {
    role_arn     = "arn:aws:iam::${var.prod_account_id}:role/OrganizationAccountAccessRole"
    session_name = "tag-pipeline-deploy"
  }
}

variable "region" {
  type    = string
  default = "us-east-1"
}

variable "pipeline_account_id" {
  description = "Account that hosts the pipeline (queue, rule, Lambda)."
  type        = string
  default     = "111111111111"
}

variable "dev_account_id" {
  type    = string
  default = "222222222222"
}

variable "prod_account_id" {
  type    = string
  default = "333333333333"
}

module "tag_pipeline" {
  source = "../modules/tag-pipeline"

  name              = "tag-compliance"
  lambda_account_id = var.pipeline_account_id

  default_environment = "dev"
  account_environments = {
    (var.pipeline_account_id) = "dev"
    (var.dev_account_id)      = "dev"
    (var.prod_account_id)     = "prod"
  }

  # Allowlisted cross-account roles (created by modules/member-tagging-role in
  # each member account). Only these ARNs may be assumed.
  cross_account_role_arns = [
    "arn:aws:iam::${var.dev_account_id}:role/TagPipelineTaggingRole",
    "arn:aws:iam::${var.prod_account_id}:role/TagPipelineTaggingRole",
  ]
  cross_account_role_accounts = {
    "arn:aws:iam::${var.dev_account_id}:role/TagPipelineTaggingRole"  = var.dev_account_id
    "arn:aws:iam::${var.prod_account_id}:role/TagPipelineTaggingRole" = var.prod_account_id
  }

  managedby_value = "tag-compliance-pipeline"

  # Ship in dry-run mode first; flip to false only after log review.
  dry_run         = true
  max_concurrency = 5
  batch_size      = 10

  alarm_email = "" # set to an ops mailing list in real deployments

  tags = {
    workload = "tag-compliance"
  }
}

# Example of deploying the member role in the prod account. In practice you
# run this from a separate workspace/state authenticated into the member
# account; shown here to document the wiring.
module "prod_tagging_role" {
  source = "../modules/member-tagging-role"

  providers = {
    aws = aws.prod_member
  }

  pipeline_role_arn        = module.tag_pipeline.lambda_role_arn
  trusted_pipeline_account = var.pipeline_account_id
}