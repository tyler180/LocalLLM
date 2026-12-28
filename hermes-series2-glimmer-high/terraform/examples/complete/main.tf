# Concrete example: one central (own) account, two cross-account
# source accounts, dry-run on. Build the Lambda first:
#
#   ./scripts/build.sh        # writes build/lambda.zip
#   cd terraform/examples/complete
#   terraform init
#   terraform plan -var own_account_id=111111111111 ...
#
# This example is only validated offline in CI-style checks
# (terraform init -backend=false && terraform validate). It is never
# applied by this repository's tests.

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
  # Offline-friendly defaults; real deployments supply credentials via
  # the standard chain and should remove these skip flags.
  skip_credentials_validation = true
  skip_metadata_api_check     = true
  skip_requesting_account_id  = true
}

variable "aws_region" {
  description = "Region of the central (own) account infrastructure."
  type        = string
  default     = "us-east-1"
}

variable "own_account_id" {
  description = "Account ID the Lambda runs in."
  type        = string
}

variable "lambda_zip_path" {
  description = "Path to the built Lambda zip, relative to this example."
  type        = string
  default     = "../../../build/lambda.zip"
}

variable "alarm_actions" {
  description = "SNS topic ARNs notified on alarms."
  type        = list(string)
  default     = []
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix    = "acme"
  own_account_id = var.own_account_id

  # Source account -> environment. 111... is the own (central) account.
  environment_by_account = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  # Cross-account roles in the source accounts. The role in each source
  # account must trust own_account_id and be named exactly as below.
  role_by_account = {
    "222222222222" = "arn:aws:iam::222222222222:role/tag-compliance"
    "333333333333" = "arn:aws:iam::333333333333:role/tag-compliance"
  }
  cross_account_role_arns = [
    "arn:aws:iam::222222222222:role/tag-compliance",
    "arn:aws:iam::333333333333:role/tag-compliance",
  ]

  lambda_zip_path = var.lambda_zip_path
  dry_run         = true
  alarm_actions   = var.alarm_actions
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}

output "lambda_name" {
  value = module.tag_compliance.lambda_name
}
