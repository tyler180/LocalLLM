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

variable "lambda_zip_path" {
  type    = string
  default = "build/lambda.zip"
}

variable "dry_run" {
  type    = bool
  default = true
}

module "pipeline" {
  source = "../..//modules/tag-pipeline"

  name_prefix     = "tag-pipeline"
  lambda_zip_path = var.lambda_zip_path
  dry_run         = var.dry_run
  role_name       = "TaggingRole"
  allowed_roles   = ["TaggingRole"]
  managedby       = "tag-pipeline"
  account_environments = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }
}

output "queue_url" {
  value = module.pipeline.queue_url
}

output "lambda_function_name" {
  value = module.pipeline.lambda_function_name
}
