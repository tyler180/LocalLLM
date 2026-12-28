# Example: deploy the member-account tagging role in account 111111111111,
# trusting the pipeline home account 999999999999. Run this IN the member
# account (e.g. with a profile assuming an admin there).

terraform {
  required_version = ">= 1.5.0"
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

module "member_role" {
  source = "../../modules/tag-compliance-member-role"

  name                = "TagComplianceRole"
  trusted_account_ids = ["999999999999"]

  tags = {
    ManagedBy = "terraform"
  }
}

output "role_arn" {
  # Add this to the pipeline stack's role_allowlist.
  value = module.member_role.role_arn
}
