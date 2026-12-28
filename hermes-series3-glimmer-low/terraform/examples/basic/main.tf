terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}
variable "central_account_id" { type = string }
variable "lambda_zip_path" { type = string }

provider "aws" {
  region = var.aws_region
}

module "tag_pipeline" {
  source             = "../../modules/tag-pipeline"
  name_prefix        = "tag-compliance"
  lambda_zip_path    = var.lambda_zip_path
  central_account_id = var.central_account_id
  account_environments_json = jsonencode({
    "111111111111" = "prod"
    "222222222222" = "qa"
    "333333333333" = "dev"
  })
  cross_account_roles_json = jsonencode({
    "111111111111" = "arn:aws:iam::111111111111:role/TagCompliance"
    "222222222222" = "arn:aws:iam::222222222222:role/TagCompliance"
    "333333333333" = "arn:aws:iam::333333333333:role/TagCompliance"
  })
  lambda_environment = { DRY_RUN = "true" }
}

output "queue_url" { value = module.tag_pipeline.queue_url }
output "lambda_function_name" { value = module.tag_pipeline.lambda_function_name }
