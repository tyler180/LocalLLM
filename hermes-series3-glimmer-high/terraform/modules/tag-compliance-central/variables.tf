variable "name_prefix" {
  description = "Prefix for all resources, e.g. \"tag-compliance\"."
  type        = string
  default     = "tag-compliance"
}

variable "lambda_zip_path" {
  description = "Path to the built Lambda artifact (zip containing a `bootstrap` binary). Build it with scripts/build.sh. Relative to the Terraform working directory."
  type        = string
}

variable "account_env_mapping" {
  description = "Map of 12-digit source account ID -> environment (dev, qa, prod). Passed to the Lambda as ACCOUNT_ENV_MAPPING and used as the cross-account allowlist."
  type        = map(string)

  validation {
    condition     = alltrue([for env in values(var.account_env_mapping) : contains(["dev", "qa", "prod"], env)])
    error_message = "account_env_mapping values must be dev, qa, or prod."
  }
}

variable "role_arn_mapping" {
  description = "Optional map of source account ID -> STS role ARN to assume. When omitted, the Lambda assumes arn:aws:sts::<account>:role/<role_name>."
  type        = map(string)
  default     = {}
}

variable "role_name" {
  description = "Fallback cross-account role name assumed in each source account."
  type        = string
  default     = "TagComplianceRole"
}

variable "managedby" {
  description = "Value written for the managedby tag when absent."
  type        = string
  default     = "tag-compliance"
}

variable "dry_run" {
  description = "When true (default) the Lambda computes and logs planned tag writes but never writes. Set to false only after dry-run validation."
  type        = bool
  default     = true
}

variable "source_accounts" {
  description = "Source accounts that may deliver events to the central queue. Each entry: { account_id, region } of the EventBridge event bus that targets the queue."
  type = list(object({
    account_id = string
    region     = string
  }))
  default = []
}

variable "queue_visibility_timeout_seconds" {
  description = "SQS visibility timeout. Must be >= the Lambda timeout, so a timed-out invocation is not redelivered while still running."
  type        = number
  default     = 180
}

variable "queue_max_receive_count" {
  description = "Redrive threshold: after this many receives without a successful delete, the message goes to the DLQ."
  type        = number
  default     = 3
}

variable "queue_message_retention_seconds" {
  description = "How long messages (and DLQ messages) are retained."
  type        = number
  default     = 1209600 # 14 days
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout. Keep below the queue visibility timeout."
  type        = number
  default     = 60
}

variable "lambda_memory_mb" {
  type    = number
  default = 256
}

variable "lambda_architecture" {
  description = "arm64 (Graviton) by default; the build script targets arm64."
  type        = string
  default     = "arm64"
}

variable "event_source_batch_size" {
  description = "SQS records per Lambda invocation."
  type        = number
  default     = 10
}

variable "event_source_maximum_batching_window_seconds" {
  type    = number
  default = 5
}

variable "event_source_maximum_concurrency" {
  description = "Lambda event-source-mapping concurrency (concurrent invocations). Distinct from the in-handler record concurrency of 5."
  type        = number
  default     = 5
}

variable "log_retention_days" {
  type    = number
  default = 30
}

variable "alarm_sns_topic_arn" {
  description = "Optional SNS topic for CloudWatch alarms. When empty, alarms are created without actions."
  type        = string
  default     = ""
}

variable "tags" {
  description = "Tags applied to supported resources."
  type        = map(string)
  default     = {}
}
