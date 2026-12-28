variable "name_prefix" {
  description = "Prefix for all resource names, e.g. \"acme\"."
  type        = string
}

variable "own_account_id" {
  description = "Account ID the Lambda runs in. Tagging this account needs no AssumeRole."
  type        = string
  validation {
    condition     = length(var.own_account_id) == 12 && can(regex("^[0-9]{12}$", var.own_account_id))
    error_message = "own_account_id must be a 12-digit AWS account ID."
  }
}

variable "environment_by_account" {
  description = "Map of source account ID -> environment (dev|qa|prod). Only mapped accounts are tagged; others are dropped and logged."
  type        = map(string)
  validation {
    condition = alltrue([
      for k, v in var.environment_by_account :
      can(regex("^[0-9]{12}$", k)) && contains(["dev", "qa", "prod"], v)
    ])
    error_message = "environment_by_account keys must be 12-digit account IDs and values must be dev, qa, or prod."
  }
}

variable "cross_account_role_arns" {
  description = "Role ARNs the Lambda may AssumeRole into for cross-account tagging. Only these ARNs are allowed by IAM."
  type        = list(string)
  default     = []
}

variable "role_by_account" {
  description = "Map of source account ID -> role ARN to assume for that account. Must be a subset of cross_account_role_arns."
  type        = map(string)
  default     = {}
}

variable "lambda_zip_path" {
  description = "Path to the built Lambda zip (see scripts/build.sh). The zip must contain a file named \"bootstrap\"."
  type        = string
}

variable "lambda_architectures" {
  description = "Lambda architectures."
  type        = list(string)
  default     = ["arm64"]
}

variable "dry_run" {
  description = "When true (default), the Lambda reads existing tags and logs planned changes without writing tags."
  type        = bool
  default     = true
}

variable "managed_by" {
  description = "Value written to the managedby tag."
  type        = string
  default     = "tag-compliance"
}

variable "max_retries" {
  description = "In-handler retries for retryable (throttling / 5xx) tag API errors."
  type        = number
  default     = 3
}

variable "max_concurrency" {
  description = "Maximum messages handled concurrently within one Lambda invocation."
  type        = number
  default     = 5
}

variable "event_names" {
  description = "CloudTrail event names forwarded by the EventBridge rule."
  type        = list(string)
  default     = ["RunInstances", "CreateVolume", "CreateDBInstance"]
}

variable "batch_size" {
  description = "SQS event source mapping batch size."
  type        = number
  default     = 10
}

variable "maximum_batching_window_seconds" {
  description = "SQS event source mapping maximum batching window."
  type        = number
  default     = 5
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout. Must be <= visibility_timeout_seconds."
  type        = number
  default     = 60
}

variable "lambda_memory_size" {
  description = "Lambda memory."
  type        = number
  default     = 256
}

variable "visibility_timeout_seconds" {
  description = "SQS main queue visibility timeout."
  type        = number
  default     = 120
}

variable "max_receive_count" {
  description = "After this many receives, a message is moved to the DLQ."
  type        = number
  default     = 5
}

variable "lambda_scaling_max_concurrency" {
  description = "Event source mapping scaling_config maximum_concurrency (concurrent Lambda invocations)."
  type        = number
  default     = 10
}

variable "alarm_actions" {
  description = "ARNs (e.g. SNS topics) notified when alarms fire. Empty = alarms only."
  type        = list(string)
  default     = []
}

variable "log_retention_days" {
  description = "CloudWatch log group retention."
  type        = number
  default     = 14
}

variable "tags" {
  description = "Tags applied to Terraform-managed resources."
  type        = map(string)
  default     = {}
}
