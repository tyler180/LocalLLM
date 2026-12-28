variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "home_account_id" {
  description = "Account ID the pipeline runs in (uses its own credentials for tagging)."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.home_account_id))
    error_message = "home_account_id must be a 12-digit AWS account ID."
  }
}

variable "environment_account_map" {
  description = "Map of source account ID to environment (dev/qa/prod). Accounts absent here are skipped by the Lambda."
  type        = map(string)

  validation {
    condition = alltrue([
      for env in values(var.environment_account_map) : contains(["dev", "qa", "prod"], env)
    ])
    error_message = "Every mapped environment must be one of dev, qa, prod."
  }
}

variable "managed_by_value" {
  description = "Value applied to the mandatory 'managedby' tag."
  type        = string
}

variable "cross_account_role_arns" {
  description = "Explicit role ARNs to assume for specific foreign accounts (takes precedence over the template)."
  type        = map(string)
  default     = {}
}

variable "cross_account_role_arn_pattern" {
  description = "IAM role ARN template for cross-account tagging; %s is replaced with the account ID. The role must exist in each target account with a trust policy allowing the pipeline role and enforcing the external ID."
  type        = string
  default     = "arn:aws:iam::%s:role/tag-compliance-role"
}

variable "cross_account_external_id" {
  description = "External ID passed to sts:AssumeRole for cross-account roles. Confused-deputy protection."
  type        = string
  default     = ""
  sensitive   = true
}

variable "allowed_accounts" {
  description = "Extra foreign account IDs the pipeline may assume roles in (beyond environment_account_map keys)."
  type        = list(string)
  default     = []
}

variable "dry_run" {
  description = "When true (default) the Lambda logs intended tag changes without writing them."
  type        = bool
  default     = true
}

variable "max_concurrency" {
  description = "Bound on simultaneous in-flight tagging operations (also set as Lambda reserved concurrency)."
  type        = number
  default     = 5
}

variable "lambda_package_path" {
  description = "Path to the Lambda deployment zip (see scripts/build.sh)."
  type        = string
}

variable "log_retention_days" {
  description = "CloudWatch log retention for the Lambda log group."
  type        = number
  default     = 30
}

variable "queue_retention_seconds" {
  description = "SQS main queue message retention."
  type        = number
  default     = 86400 # 1 day, well within EventBridge replay window needs
}

variable "dlq_retention_seconds" {
  description = "DLQ message retention; keep long so poisoned messages survive for forensics."
  type        = number
  default     = 1209600 # 14 days
}

variable "max_receive_count" {
  description = "Redrive policy: messages failing more often than this move to the DLQ."
  type        = number
  default     = 5
}

variable "batch_size" {
  description = "SQS event source mapping batch size. Keep small: partial-batch-failure redelivery granularity equals batch size."
  type        = number
  default     = 10
}

variable "alarm_email" {
  description = "Optional email subscription for DLQ/error alarms (creates an SNS topic + email subscription)."
  type        = string
  default     = ""
}

variable "tags" {
  description = "Extra tags applied to all resources."
  type        = map(string)
  default     = {}
}
