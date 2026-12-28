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
  region = "us-east-1"
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name              = "tag-compliance-example"
  lambda_zip_path   = "../../../build/tag-compliance.zip"
  managed_by        = "tag-compliance"
  dry_run           = true
  batch_size        = 10
  max_receive_count = 5
  source_accounts   = ["111111111111", "222222222222"]

  account_environments = {
    "111111111111" = "dev"
    "222222222222" = "prod"
  }
  allowed_roles = {
    "111111111111" = "arn:aws:iam::111111111111:role/TagCompliance"
    "222222222222" = "arn:aws:iam::222222222222:role/TagCompliance"
  }
}

output "queue_url" { value = module.tag_compliance.queue_url }
output "lambda_name" { value = module.tag_compliance.lambda_name }
