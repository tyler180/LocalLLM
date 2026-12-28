variable "name_prefix" {
  description = "Prefix for all resources created by this module."
  type        = string
  default     = "tag-compliance"
}

variable "central_account_id" {
  description = "Account that owns the queue and Lambda (the central account)."
  type        = string
}

variable "source_account_ids" {
  description = "Source (workload) account IDs allowed to deliver events to the queue."
  type        = list(string)
}

variable "environment_account_map" {
  description = "Map of source account ID to environment (dev, qa or prod). Passed to Lambda as ACCOUNT_ENVIRONMENTS_JSON."
  type        = map(string)

  validation {
    condition = alltrue([
      for env in values(var.environment_account_map) : contains(["dev", "qa", "prod"], env)
    ])
    error_message = "environment_account_map values must be dev, qa or prod."
  }
}

variable "role_arns" {
  description = "Allowlisted cross-account role per source account. Lambda assumes only these roles."
  type        = map(string)
}

variable "dry_run" {
  description = "When true (default) the Lambda logs what it would do and applies no tags."
  type        = bool
  default     = true
}

variable "managed_by" {
  description = "Value for the managedby tag."
  type        = string
  default     = "tag-compliance"
}

variable "lambda_zip_path" {
  description = "Path to the packaged Lambda zip (bootstrap binary). Build with scripts/build.sh."
  type        = string
}

variable "lambda_timeout_seconds" {
  type    = number
  default = 60
}

variable "lambda_memory_mb" {
  type    = number
  default = 512
}

variable "queue_visibility_timeout_seconds" {
  description = "Must exceed the Lambda timeout so a message is not redelivered while still being processed."
  type        = number
  default     = 300
}

variable "max_receive_count" {
  description = "Deliveries before a message is moved to the DLQ."
  type        = number
  default     = 5
}

variable "message_retention_seconds" {
  type    = number
  default = 86400
}

variable "dlq_retention_seconds" {
  type    = number
  default = 1209600
}

variable "batch_size" {
  description = "Lambda event source mapping batch size (max 10 for ReportBatchItemFailures)."
  type        = number
  default     = 10
}

variable "maximum_batching_window_seconds" {
  type    = number
  default = 5
}

variable "alarm_actions" {
  description = "Notification targets (e.g. SNS topic ARNs) for CloudWatch alarms."
  type        = list(string)
  default     = []
}

variable "log_retention_days" {
  type    = number
  default = 30
}
