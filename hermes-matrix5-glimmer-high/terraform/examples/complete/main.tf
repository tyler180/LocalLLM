terraform {
  required_version = ">= 1.5"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
  }
}

provider "aws" {
  region = var.aws_region
  # No credentials are embedded. Local `terraform init -backend=false`
  # and `terraform validate` need none; plan/apply use the operator's
  # ambient AWS credentials.
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "execution_account_id" {
  description = "Account running the Lambda in this example."
  type        = string
  default     = "111122223333"
}

variable "alarm_topic_arn" {
  description = "Optional SNS topic ARN for alarms. Empty disables alarm actions."
  type        = string
  default     = ""
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix          = "tag-compliance-example"
  dry_run              = true # flip to false only after a dry-run review
  managed_by           = "platform-team"
  execution_account_id = var.execution_account_id
  account_environments = {
    "111122223333" = "dev"
    "444455556666" = "prod"
  }
  role_by_account = {
    # The role in 444455556666 must be created there (see README:
    # deploy the module with create_target_role=true in that account)
    # and its ARN must match this entry exactly.
    "444455556666" = "arn:aws:iam::444455556666:role/TagComplianceRole"
  }
  allowed_regions   = ["us-east-1", "eu-west-1"]
  lambda_zip_path   = "${path.module}/../../../build/tag-compliance.zip"
  alarm_action_arns = var.alarm_topic_arn != "" ? [var.alarm_topic_arn] : []
}
