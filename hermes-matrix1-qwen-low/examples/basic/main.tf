provider "aws" {
  region = var.aws_region

  default_tags {
    tags = {
      Project   = "tag-compliance-pipeline"
      ManagedBy = "terraform"
    }
  }
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

module "tag_compliance" {
  source = "../../terraform/modules/tag-compliance-pipeline"

  name_prefix = "tag-compliance-example"

  # Concrete account -> environment mapping for the example org.
  account_environment = {
    "111111111111" = "dev"
    "222222222222" = "prod"
  }

  # Cross-account tagging: the hub Lambda assumes this role in 222222222222.
  allowed_cross_account_roles = {
    "222222222222" = ["arn:aws:iam::222222222222:role/aws-tag-compliance-role"]
  }

  # Also create the tagger role in THIS account so the example is complete
  # for a single-account deployment.
  create_tagger_role     = true
  target_role_name       = "aws-tag-compliance-role"
  trusted_principal_arns = [] # defaults to the pipeline Lambda role

  dry_run     = true # example stays safe; flip to false in real accounts
  batch_size  = 10
  alarm_email = null # set an email to enable SNS alarm routing

  tags = {
    Environment = "dev"
  }
}

output "queue_url" {
  value = module.tag_compliance.pipeline_queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}

output "lambda_name" {
  value = module.tag_compliance.lambda_function_name
}
