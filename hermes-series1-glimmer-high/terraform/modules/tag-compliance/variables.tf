variable "name_prefix" {
  description = "Prefix for created resource names."
  type        = string
  default     = "tag-compliance"
}

variable "event_bus_name" {
  description = "EventBridge event bus name that receives CloudTrail events."
  type        = string
  default     = "default"
}

variable "lambda_zip_path" {
  description = "Path to the packaged Lambda zip (bootstrap binary). Build with make package."
  type        = string
}

variable "lambda_timeout" {
  description = "Lambda timeout in seconds."
  type        = number
  default     = 60
}

variable "lambda_memory_size" {
  description = "Lambda memory in MB."
  type        = number
  default     = 512
}

variable "lambda_architectures" {
  description = "Lambda architectures."
  type        = list(string)
  default     = ["arm64"]
}

variable "dry_run" {
  description = "When true (default), the Lambda logs what it would tag and makes no tag writes."
  type        = bool
  default     = true
}

variable "managed_by" {
  description = "Value for the required managedby tag."
  type        = string
  default     = "tag-compliance"
}

variable "account_env_mappings" {
  description = "Map of AWS account ID to environment (dev, qa, or prod). The Lambda derives the environment tag from this map."
  type        = map(string)
}

variable "allowed_accounts" {
  description = "Account IDs allowed for cross-account AssumeRole. Defaults to the keys of account_env_mappings."
  type        = list(string)
  default     = []
}

variable "cross_account_role_name" {
  description = "Name of the role assumed in each target account."
  type        = string
  default     = "TagComplianceRole"
}

variable "cross_account_role_arn_template" {
  description = "Template for the cross-account role ARN. Must contain {account}; {role} is also expanded."
  type        = string
  default     = "arn:aws:iam:{account}:role/{role}"
}

variable "max_concurrency" {
  description = "Maximum in-flight messages per batch and maximum Lambda concurrency for the event source mapping. Must be 1-5."
  type        = number
  default     = 5

  validation {
    condition     = var.max_concurrency >= 1 && var.max_concurrency <= 5
    error_message = "max_concurrency must be between 1 and 5."
  }
}

variable "batch_size" {
  description = "SQS batch size for the Lambda event source mapping."
  type        = number
  default     = 10
}

variable "maximum_batching_window_in_seconds" {
  description = "Maximum batching window for the event source mapping."
  type        = number
  default     = 5
}

variable "max_receive_count" {
  description = "Receive count before a message is moved to the DLQ."
  type        = number
  default     = 3
}

variable "visibility_timeout_seconds" {
  description = "SQS visibility timeout. Must be at least 6x the Lambda timeout."
  type        = number
  default     = 360

  validation {
    condition     = var.visibility_timeout_seconds >= var.lambda_timeout * 6
    error_message = "visibility_timeout_seconds must be at least 6x lambda_timeout."
  }
}

variable "message_retention_seconds" {
  description = "SQS message retention in seconds."
  type        = number
  default     = 345600
}

variable "alarm_actions" {
  description = "Notification ARNs (e.g. SNS topic) for CloudWatch alarms."
  type        = list(string)
  default     = []
}

variable "alarm_enabled" {
  description = "Create CloudWatch alarms for DLQ depth, Lambda errors, and queue age."
  type        = bool
  default     = true
}

variable "log_retention_days" {
  description = "CloudWatch log retention for the Lambda log group."
  type        = number
  default     = 30
}

variable "tags" {
  description = "Tags applied to taggable resources."
  type        = map(string)
  default     = {}
}
