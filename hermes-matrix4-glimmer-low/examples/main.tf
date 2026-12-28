terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
  # No backend configured: use -backend=false for offline validation.
}

provider "aws" {
  region = var.aws_region
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}
variable "lambda_zip_path" {
  type    = string
  default = "../build/bootstrap.zip"
}

module "tag_pipeline" {
  source = "../terraform/modules/tag-pipeline"

  name_prefix          = "example-tag"
  aws_region           = var.aws_region
  lambda_function_name = "example-tag-compliance"
  lambda_zip_path      = var.lambda_zip_path
  dry_run              = true
  account_environments = {
    "111111111111" = "dev"
    "222222222222" = "prod"
  }
  role_allowlist = {
    "111111111111" = "arn:aws:iam::111111111111:role/TagComplianceRole"
    "222222222222" = "arn:aws:iam::222222222222:role/TagComplianceRole"
  }
  alarm_email = ""
}
