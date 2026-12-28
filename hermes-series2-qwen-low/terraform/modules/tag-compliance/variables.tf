variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]{1,30}$", var.name_prefix))
    error_message = "name_prefix must be lowercase alphanumeric with hyphens, 2-31 chars."
  }
}

variable "account_env_map" {
  description = "Map of AWS account IDs to enforced environment values (dev/qa/prod or any configured value)."
  type        = map(string)

  validation {
    condition     = length(var.account_env_map) > 0
    error_message = "account_env_map must contain at least one account."
  }
  validation {
    condition     = alltrue([for k, v in var.account_env_map : trimspace(k) != "" && trimspace(v) != ""])
    error_message = "account_env_map keys and values must be non-empty."
  }
}

variable "role_allowlist" {
  description = "Map of target account IDs to IAM role ARNs the Lambda may assume for cross-account tagging."
  type        = map(string)
  default     = {}

  validation {
    condition = alltrue([
      for account, arn in var.role_allowlist :
      can(regex("^arn:aws:iam::[0-9]{12}:role/.+", arn))
    ])
    error_message = "Every role_allowlist value must be a valid IAM role ARN."
  }
}

variable "managed_by" {
  description = "Value enforced for the required 'managedby' tag."
  type        = string
  default     = "tag-compliance-pipeline"
}

variable "dry_run" {
  description = "When true (default), the pipeline evaluates and logs but never writes tags."
  type        = bool
  default     = true
}

variable "log_level" {
  description = "Lambda log level: debug, info, warn, or error."
  type        = string
  default     = "info"

  validation {
    condition     = contains(["debug", "info", "warn", "error"], var.log_level)
    error_message = "log_level must be one of debug, info, warn, error."
  }
}

variable "lambda_package_path" {
  description = "Path to the Lambda deployment zip (built by the Makefile). Set to null to skip packaging and use an existing artifact elsewhere."
  type        = string
  default     = null
}

variable "lambda_architecture" {
  description = "Lambda architecture: arm64 or x86_64."
  type        = string
  default     = "arm64"

  validation {
    condition     = contains(["arm64", "x86_64"], var.lambda_architecture)
    error_message = "lambda_architecture must be arm64 or x86_64."
  }
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout in seconds. Keep below the SQS visibility timeout."
  type        = number
  default     = 120
}

variable "lambda_memory_mb" {
  description = "Lambda memory in MB."
  type        = number
  default     = 256
}

variable "max_concurrency" {
  description = "Event source mapping maximum concurrency. Capped at 5 by the application."
  type        = number
  default     = 5

  validation {
    condition     = var.max_concurrency >= 1 && var.max_concurrency <= 5
    error_message = "max_concurrency must be between 1 and 5."
  }
}

variable "batch_size" {
  description = "SQS event source mapping batch size."
  type        = number
  default     = 10

  validation {
    condition     = var.batch_size >= 1 && var.batch_size <= 10
    error_message = "batch_size must be between 1 and 10 (SQS limit)."
  }
}

variable "visibility_timeout_seconds" {
  description = "SQS visibility timeout. Must exceed the Lambda timeout plus processing headroom."
  type        = number
  default     = 300
}

variable "message_retention_seconds" {
  description = "SQS message retention period."
  type        = number
  default     = 1209600 # 14 days
}

variable "max_receive_count" {
  description = "How many times a message may fail before redrive moves it to the DLQ."
  type        = number
  default     = 5
}

variable "dlq_max_receive_count" {
  description = "Reserved for future DLQ reprocessing tooling; currently unused."
  type        = number
  default     = 0
}

variable "event_bus_name" {
  description = "EventBridge event bus name. 'default' uses the default bus (CloudTrail events land there)."
  type        = string
  default     = "default"
}

variable "event_pattern_sources" {
  description = "EventBridge rule: CloudTrail event sources to match."
  type        = list(string)
  default     = ["aws.ec2", "aws.rds"]
}

variable "event_pattern_names" {
  description = "EventBridge rule: CloudTrail event names to match."
  type        = list(string)
  default     = ["RunInstances", "CreateVolume", "CreateDBInstance"]
}

variable "alarm_topic_arn" {
  description = "Optional SNS topic ARN for alarm notifications. Alarms are created regardless; notifications require a topic."
  type        = string
  default     = null
}

variable "log_retention_days" {
  description = "CloudWatch log group retention for the Lambda."
  type        = number
  default     = 30
}

variable "tags" {
  description = "Extra tags applied to all created resources."
  type        = map(string)
  default     = {}
}