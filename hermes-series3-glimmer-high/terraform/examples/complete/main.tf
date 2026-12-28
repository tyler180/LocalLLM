terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0, < 6.0"
    }
  }
  # No backend block: this example is intentionally local-only for
  # validation. Add a remote backend (S3 + DynamoDB lock) before any
  # real deployment, with state encrypted.
}

provider "aws" {
  region = var.central_region
  default_tags {
    tags = {
      Project   = "tag-compliance"
      ManagedBy = "terraform"
    }
  }
}

# One provider alias per source account. Credentials for each alias are
# supplied by the operator's existing AWS configuration (profiles / SSO)
# — this example never reads or stores credentials in code.
provider "aws" {
  alias  = "dev"
  region = var.source_accounts["dev"].region
}

provider "aws" {
  alias  = "qa"
  region = var.source_accounts["qa"].region
}

provider "aws" {
  alias  = "prod"
  region = var.source_accounts["prod"].region
}

locals {
  # environment is derived from the account mapping, exactly as the
  # Lambda computes it.
  account_env_mapping = {
    for key, acct in var.source_accounts : acct.account_id => acct.environment
  }

  source_account_list = [
    for key, acct in var.source_accounts : {
      account_id = acct.account_id
      region     = acct.region
    }
  ]
}

module "central" {
  source = "../../modules/tag-compliance-central"

  name_prefix         = "tag-compliance"
  lambda_zip_path     = var.lambda_zip_path
  account_env_mapping = local.account_env_mapping
  role_name           = "TagComplianceRole"
  managedby           = "tag-compliance"
  dry_run             = var.dry_run
  source_accounts     = local.source_account_list

  # No role_arn_mapping: the Lambda derives
  # arn:aws:sts::<account>:role/TagComplianceRole from role_name, which
  # is exactly the role the source modules create. Deriving it here
  # avoids a module dependency cycle (source modules need the central
  # queue ARN, the central Lambda needs the source role ARNs).
}

# Explicit per-account module calls (one per provider alias). A
# for_each module cannot select a provider alias dynamically, so each
# source account gets its own module block.
module "source_dev" {
  source = "../../modules/tag-compliance-source"
  providers = {
    aws = aws.dev
  }

  central_account_id = var.central_account_id
  queue_arn          = module.central.queue_arn
  role_name          = "TagComplianceRole"
}

module "source_qa" {
  source = "../../modules/tag-compliance-source"
  providers = {
    aws = aws.qa
  }

  central_account_id = var.central_account_id
  queue_arn          = module.central.queue_arn
  role_name          = "TagComplianceRole"
}

module "source_prod" {
  source = "../../modules/tag-compliance-source"
  providers = {
    aws = aws.prod
  }

  central_account_id = var.central_account_id
  queue_arn          = module.central.queue_arn
  role_name          = "TagComplianceRole"
}
