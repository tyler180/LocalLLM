variable "project" {
  description = "Project name, used as a resource name prefix."
  type        = string
}

variable "environment" {
  description = "Deployment environment of the pipeline itself (dev/qa/prod)."
  type        = string
  validation {
    condition     = contains(["dev", "qa", "prod"], var.environment)
    error_message = "environment must be dev, qa or prod."
  }
}

variable "hub_account_id" {
  description = "Account ID the pipeline runs in. Defaults to the deploying credentials' account."
  type        = string
  default     = ""
}

variable "account_env_map" {
  description = "Map of AWS account ID to enforced environment (dev/qa/prod) for the environment tag."
  type        = map(string)
  default     = {}

  validation {
    condition     = alltrue([for k, v in var.account_env_map : contains(["dev", "qa", "prod"], v)])
    error_message = "Every account must map to dev, qa or prod."
  }
}

variable "member_roles" {
  description = "Map of member account ID to the cross-account tagging role ARN (allowlist)."
  type        = map(string)
  default     = {}
}

variable "member_role_arns" {
  description = "Explicit list of member role ARNs the Lambda may assume (for the IAM policy). Derived from member_roles when empty."
  type        = list(string)
  default     = []
}

variable "managedby" {
  description = "Value for the required managedby tag."
  type        = string
  default     = "platform-team"
}

variable "dry_run" {
  description = "When true (default) the pipeline logs planned tag changes but never writes tags."
  type        = bool
  default     = true
}

variable "lambda_zip_path" {
  description = "Path to the built Lambda deployment package (see Makefile: make build-lambda)."
  type        = string
}

variable "batch_size" {
  description = "SQS batch size for the event source mapping."
  type        = number
  default     = 10
  validation {
    condition     = var.batch_size >= 1 && var.batch_size <= 10
    error_message = "batch_size must be between 1 and 10."
  }
}

variable "maximum_concurrency" {
  description = "Reserved concurrency for the Lambda function; bounds concurrent invocations."
  type        = number
  default     = 5
}

variable "max_concurrency" {
  description = "In-function worker bound passed to the Lambda (TAG_MAX_CONCURRENCY)."
  type        = number
  default     = 5
}

variable "max_retries" {
  description = "In-function retries for transient AWS errors before failing the message back."
  type        = number
  default     = 3
}

variable "max_receive_count" {
  description = "SQS receives before a message is redriven to the DLQ."
  type        = number
  default     = 4
}

variable "dedup_ttl_seconds" {
  description = "How long processed event IDs are deduplicated in memory."
  type        = number
  default     = 600
}

variable "retry_base_backoff_ms" {
  description = "Base exponential backoff for in-function retries (ms)."
  type        = number
  default     = 250
}

variable "visibility_timeout_seconds" {
  description = "SQS visibility timeout; must exceed Lambda timeout."
  type        = number
  default     = 300
}

variable "queue_retention_seconds" {
  description = "Message retention on the main queue."
  type        = number
  default     = 345600 # 4 days
}

variable "dlq_retention_seconds" {
  description = "Message retention on the DLQ (maximum for standard queues)."
  type        = number
  default     = 1209600 # 14 days
}

variable "log_retention_days" {
  description = "CloudWatch log retention for the Lambda."
  type        = number
  default     = 30
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout; keep below visibility_timeout_seconds."
  type        = number
  default     = 120
}

variable "lambda_memory_mb" {
  description = "Lambda memory allocation."
  type        = number
  default     = 256
}

variable "iterator_age_alarm_seconds" {
  description = "Alarm when the oldest message in the queue is older than this."
  type        = number
  default     = 900
}

variable "alarm_topic_arn" {
  description = "Optional SNS topic arn for alarm notifications."
  type        = string
  default     = null
}

variable "tags" {
  description = "Tags applied to all resources."
  type        = map(string)
  default     = {}
}