# Concrete example: one pipeline deployment in the "pipeline" account
# (444444444444) enforcing tags across dev/qa/prod member accounts.
#
# This example is for documentation and `terraform validate`; deploying it
# requires real accounts and the Lambda zip built by `make build`.

terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0.0"
    }
  }
}

provider "aws" {
  region = var.aws_region
  # Assume into the pipeline account when deploying from a workstation.
  # In CI, use the pipeline account's deployment role instead.
  assume_role {
    role_arn = "arn:aws:iam::${var.pipeline_account_id}:role/TerraformDeployRole"
  }

  default_tags {
    tags = {
      Project   = "tag-compliance"
      ManagedBy = "terraform"
    }
  }
}

variable "aws_region" {
  type    = string
  default = "us-east-1"
}

variable "pipeline_account_id" {
  description = "Account that runs the pipeline (queues, Lambda, alarms)."
  type        = string
  default     = "444444444444"
}

module "tag_compliance_pipeline" {
  source = "../../modules/tag-compliance-pipeline"

  project_name        = "tagcompliance"
  environment         = "org"
  lambda_zip_path     = "${path.root}/../../../build/tag-compliance-lambda.zip"
  lambda_architecture = "arm64"

  # Safety first: the example deploys in dry-run. Flip to false only after
  # reviewing dry-run logs for a full cycle.
  dry_run = true

  # Hard concurrency cap: 5 Lambda executions and 5 in-process workers.
  reserved_concurrency = 5

  # Small batches + partial failure reporting: one throttled message never
  # blocks its batch-mates.
  batch_size                 = 5
  max_receive_count          = 5
  visibility_timeout_seconds = 300

  # Multi-account topology: member accounts forward matched CloudTrail
  # events onto this central bus.
  event_bus_name              = "tag-compliance-events"
  cross_account_event_sources = ["111111111111", "222222222222", "333333333333"]

  # Environment enforcement: accounts must map to exactly one environment.
  account_environment_mappings = {
    dev  = ["111111111111"]
    qa   = ["222222222222"]
    prod = ["333333333333"]
  }

  # Cross-account role allowlist. These roles are created per member
  # account with modules/tag-compliance-target-role; the Lambda may only
  # assume roles listed here (checked in code and in IAM).
  cross_account_role_arns = {
    "111111111111" = "arn:aws:iam::111111111111:role/TagComplianceTargetRole"
    "222222222222" = "arn:aws:iam::222222222222:role/TagComplianceTargetRole"
    "333333333333" = "arn:aws:iam::333333333333:role/TagComplianceTargetRole"
  }

  required_tags     = ["managedby", "createdby", "environment"]
  default_managedby = "platform-team"

  alarm_sns_topic_arn = null # wire an SNS topic for paging in real use

  tags = {
    Environment = "org"
  }
}

# Member-account side roles are deployed per member account (StackSets or a
# per-account deployment pipeline), each with a provider targeting that
# member account. The block below documents the call; it is validated here
# against the example provider purely so `terraform validate` covers it.
# In a real deployment, replace the provider with one scoped to account
# 111111111111 (e.g. via assume_role or an assumed-role profile).
module "dev_target_role" {
  source = "../../modules/tag-compliance-target-role"

  role_name            = "TagComplianceTargetRole"
  pipeline_account_ids = [var.pipeline_account_id]
}

output "queue_url" {
  value = module.tag_compliance_pipeline.queue_url
}

output "dlq_url" {
  value = module.tag_compliance_pipeline.dlq_url
}

output "target_role_arn" {
  value = module.dev_target_role.role_arn
}
