# Concrete example: deploy the tag compliance pipeline in a central
# security/operations account. Dry-run is ON by default; flip dry_run = false
# only after reviewing findings in CloudWatch logs.

terraform {
  required_version = ">= 1.5.0"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
  # Default credential chain. This example never reads or embeds keys.
}

module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix     = "tag-compliance-demo"
  lambda_zip_path = "${path.root}/../../build/tag-pipeline-lambda.zip"

  # Account -> environment mapping used to derive the environment tag.
  environment_account_map = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  # Cross-account roles trusted as createdby sources. Populate with the real
  # deploy/automation roles in each member account.
  allowed_role_arns = [
    "arn:aws:iam::111111111111:role/PlatformDeployRole",
    "arn:aws:iam::222222222222:role/PlatformDeployRole",
    "arn:aws:iam::333333333333:role/DataAnalystRole",
  ]

  managed_by_default = "platform-team"
  dry_run            = true
  skip_asg_managed   = true

  max_receive_count    = 5
  visibility_timeout   = 300
  batch_size           = 10
  reserved_concurrency = 5

  log_retention_days = 30
  log_level          = "info"

  # Optional: set to an email (or SNS topic ARN wiring) for alarm notifications.
  alarm_email = ""

  tags = {
    ManagedBy = "terraform"
    Project   = "tag-compliance-benchmark"
  }
}

output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}