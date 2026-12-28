terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = { source = "hashicorp/aws", version = ">= 5.0" }
  }
}

provider "aws" {
  region = "us-east-1"
}

module "tag_pipeline" {
  source = "../../terraform/modules/tag-pipeline"

  name_prefix     = "tag-pipeline"
  aws_region      = "us-east-1"
  lambda_zip_path = "${path.module}/../../dist/bootstrap.zip"
  # Example only: replace with real account IDs.
  account_environments_json = jsonencode({
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  })
  allowed_role_arns = [
    "arn:aws:iam::111111111111:role/TagComplianceRole",
    "arn:aws:iam::222222222222:role/TagComplianceRole",
    "arn:aws:iam::333333333333:role/TagComplianceRole",
  ]
  role_arn_by_account_json = jsonencode({
    "111111111111" = "arn:aws:iam::111111111111:role/TagComplianceRole"
    "222222222222" = "arn:aws:iam::222222222222:role/TagComplianceRole"
    "333333333333" = "arn:aws:iam::333333333333:role/TagComplianceRole"
  })
  dry_run = true
}
