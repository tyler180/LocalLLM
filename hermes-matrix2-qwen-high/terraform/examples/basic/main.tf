# Concrete example: hub account runs the pipeline; three member accounts map
# to dev/qa/prod. Build the Lambda first (`make package` at the repo root),
# then `terraform init && terraform plan` in this directory.
module "tag_compliance" {
  source = "../../modules/tag-compliance"

  name_prefix = "tag-compliance"

  # Account -> environment mapping enforced by the pipeline. Accounts not
  # listed here are skipped (logged as unmapped-account).
  env_account_map = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  required_tags     = ["managedby", "createdby"]
  managedby_default = "platform-team"

  # Dry-run by default: plans are logged, no tags are written. Flip to false
  # only after reviewing dry_run_plan log lines.
  dry_run = true

  # Cross-account roles the Lambda may assume in member accounts. Each member
  # account must host a role with this exact name trusting the hub account,
  # with ec2:CreateTags / rds:AddTagsToResource permissions.
  allowed_role_names = ["tag-compliance-access"]

  lambda_archive_path = "${path.module}/../../../build/bootstrap.zip"

  # Member accounts may forward events onto the central bus.
  external_event_bus_account_ids = var.external_event_bus_account_ids

  alarm_email = var.alarm_email

  tags = {
    Project     = "tag-compliance"
    Environment = "hub"
  }
}