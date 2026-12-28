# Deploy this in each SOURCE account, with that account's own state.
# It creates only the TagComplianceRole the central Lambda assumes to
# tag EC2/RDS resources in this account. It does not create any
# EventBridge rule, queue or Lambda.
#
#   terraform init
#   terraform apply -var central_account_id=<central> -var source_account_id=<this account>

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

variable "central_account_id" {
  type = string
}

variable "source_account_id" {
  type = string
}

module "tag_compliance_role" {
  source = "../../terraform/modules/tag-compliance-role"

  central_account_id = var.central_account_id
  role_name          = "TagComplianceRole"
}

output "role_arn" {
  value = module.tag_compliance_role.role_arn
}
