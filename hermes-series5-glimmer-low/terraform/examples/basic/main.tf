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
  region = var.aws_region
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "lambda_zip_path" {
  type        = string
  description = "Path to the built Lambda deployment zip (see scripts/build.sh)"
  default     = "../../../build/bootstrap.zip"
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  lambda_zip_path = var.lambda_zip_path
  dry_run         = true

  account_environments = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  # The Lambda assumes one of these roles in each source account. Each
  # role must allow the Lambda execution role and grant only the tagging
  # actions used (see README for the cross-account role policy).
  roles = {
    "111111111111" = "arn:aws:iam::111111111111:role/tag-compliance"
    "222222222222" = "arn:aws:iam::222222222222:role/tag-compliance"
    "333333333333" = "arn:aws:iam::333333333333:role/tag-compliance"
  }
}
