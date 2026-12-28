locals {
  name = var.name_prefix

  lambda_env = {
    ACCOUNT_ENV_MAP = jsonencode(var.account_env_map)
    ROLE_ALLOWLIST  = jsonencode(var.role_allowlist)
    MANAGED_BY      = var.managed_by
    DRY_RUN         = var.dry_run ? "true" : "false"
    LOG_LEVEL       = var.log_level
    MAX_CONCURRENCY = tostring(min(var.max_concurrency, 5))
  }

  # Cross-account roles the Lambda may assume.
  assumable_role_arns = length(var.role_allowlist) > 0 ? values(var.role_allowlist) : []
}

data "aws_caller_identity" "current" {}
data "aws_region" "current" {}