terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = { source = "hashicorp/aws", version = ">= 5.0" }
  }
}

provider "aws" {
  region = "us-east-1"
  # No default tags / credentials are read by this example's validation.
}

module "tag_pipeline" {
  source = "../../modules/tag-pipeline"

  name_prefix         = "tagcompliance"
  lambda_zip_path     = "${path.module}/../../../build/tag-lambda.zip"
  managed_by          = "tag-pipeline"
  dry_run             = true
  allowed_account_ids = ["111122223333", "444455556666"]
  account_env_mapping = {
    "111122223333" = "dev"
    "444455556666" = "prod"
  }
}
