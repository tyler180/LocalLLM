# Concrete example: hub pipeline in one account ("hub"), tagging roles in two
# member accounts. Member roles are deployed with aliased providers so a
# single `terraform apply` from the hub bootstraps the whole topology.
#
# IMPORTANT: this example intentionally validates offline (no apply). See
# README.md for real deployment steps.
terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

# Hub account provider (the deploying credentials).
provider "aws" {
  region = var.aws_region

  default_tags {
    tags = {
      Project   = var.project
      ManagedBy = "terraform"
    }
  }
}

# Member-account providers. In a real deployment these assume an org
# deployment role (e.g. via variables); here they are placeholders so the
# topology is expressible in one root module.
provider "aws" {
  alias  = "member_dev"
  region = var.aws_region
  assume_role {
    role_arn     = "arn:aws:iam::${local.member_dev_account}:role/OrganizationAccountAccessRole"
    session_name = "tag-pipeline-bootstrap"
  }
}

provider "aws" {
  alias  = "member_prod"
  region = var.aws_region
  assume_role {
    role_arn     = "arn:aws:iam::${local.member_prod_account}:role/OrganizationAccountAccessRole"
    session_name = "tag-pipeline-bootstrap"
  }
}

locals {
  member_dev_account  = var.member_dev_account_id
  member_prod_account = var.member_prod_account_id
}

# --- Member accounts: tagging roles the hub may assume -----------------------

module "member_dev_tag_role" {
  source = "../../modules/member-tag-role"

  project        = var.project
  environment    = "dev"
  hub_account_id = var.hub_account_id
  external_id    = var.external_id
  tags           = var.tags

  providers = {
    aws = aws.member_dev
  }
}

module "member_prod_tag_role" {
  source = "../../modules/member-tag-role"

  project        = var.project
  environment    = "prod"
  hub_account_id = var.hub_account_id
  external_id    = var.external_id
  tags           = var.tags

  providers = {
    aws = aws.member_prod
  }
}

# --- Hub account: the pipeline itself ----------------------------------------

module "tag_pipeline" {
  source = "../../modules/tag-pipeline"

  project     = var.project
  environment = "prod"

  hub_account_id = var.hub_account_id

  # Account -> enforced environment mapping consumed by the Lambda.
  account_env_map = {
    (var.hub_account_id)        = "dev"
    (local.member_dev_account)  = "dev"
    (local.member_prod_account) = "prod"
  }

  # Allowlist of member tagging roles. Only these accounts are reachable.
  member_roles = {
    (local.member_dev_account)  = module.member_dev_tag_role.role_arn
    (local.member_prod_account) = module.member_prod_tag_role.role_arn
  }

  managedby = var.managedby
  dry_run   = var.dry_run

  lambda_zip_path = var.lambda_zip_path

  batch_size          = 10
  maximum_concurrency = 5
  max_concurrency     = 5

  tags = var.tags
}