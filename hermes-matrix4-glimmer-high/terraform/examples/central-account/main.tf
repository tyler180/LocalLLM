# Concrete example: deploy the tag-compliance pipeline into a central
# (log-archive) account. The EventBridge rule only sees CloudTrail
# events delivered to this account, so in a real multi-account setup
# deploy one instance of this example per account/region that must be
# tagged, with that account's mapping entry, or use a centralised
# CloudTrail + event delivery design and set execution_account_id to
# the central account.
#
# Build the Lambda package first (see scripts/build.sh / make build):
#   make build          # produces ./lambda.zip in the project root
# Then:
#   cd terraform/examples/central-account
#   cp terraform.tfvars.example terraform.tfvars   # edit account IDs!
#   terraform init
#   terraform plan
#   terraform apply

terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
    archive = {
      source  = "hashicorp/archive"
      version = ">= 2.0"
    }
  }
}

provider "aws" {
  region = var.aws_region
  # The deployer supplies credentials via the standard AWS SDK chain;
  # this example never reads credentials from files in the repo.
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "execution_account_id" {
  description = "Account ID of the account this example is deployed into."
  type        = string
}

variable "environment_account_mappings" {
  type = map(string)
}

variable "role_account_mappings" {
  type = map(string)
}

variable "dry_run" {
  type    = bool
  default = true
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix                  = "tag-compliance"
  managed_by                   = "platform-team"
  dry_run                      = var.dry_run
  execution_account_id         = var.execution_account_id
  environment_account_mappings = var.environment_account_mappings
  role_account_mappings        = var.role_account_mappings
  lambda_package_path          = "${path.module}/../../../lambda.zip"
  function_timeout_seconds     = 60
  max_receive_count            = 3
  alarm_sns_topic_arn          = ""
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dead_letter_queue_url" {
  value = module.tag_compliance.dead_letter_queue_url
}

output "lambda_function_name" {
  value = module.tag_compliance.lambda_function_name
}
