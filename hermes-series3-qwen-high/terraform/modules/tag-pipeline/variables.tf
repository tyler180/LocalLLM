variable "name" {
  description = "Base name for all resources created by this module."
  type        = string
}

variable "pipeline_account_id" {
  description = "Account ID the pipeline (queue + Lambda) runs in."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.pipeline_account_id))
    error_message = "pipeline_account_id must be a 12-digit AWS account ID."
  }
}

variable "account_environments" {
  description = "Map of member account ID to enforced environment tag value (dev|qa|prod)."
  type        = map(string)

  validation {
    condition = alltrue([
      for k, v in var.account_environments : contains(["dev", "qa", "prod"], v)
    ])
    error_message = "Every account environment must be one of dev, qa, prod."
  }
}

variable "cross_account_role_arns" {
  description = "Map of member account ID to the assumable IAM role ARN in that account."
  type        = map(string)
  default     = {}
}

variable "managed_by" {
  description = "Value enforced on the required 'managedby' tag."
  type        = string
  default     = "platform-team"
}

variable "dry_run" {
  description = "When true (default) the Lambda logs planned tag operations without calling write APIs."
  type        = bool
  default     = true
}

variable "regions" {
  description = "AWS regions where member-account CloudTrail events originate. The Lambda is regional; deploy one stack per region or pass the primary region here for client construction."
  type        = list(string)
  default     = ["us-east-1"]
}

variable "lambda_package_path" {
  description = "Path to the Lambda deployment zip (produced by build/build.sh)."
  type        = string
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout in seconds. Must exceed SQS visibility timeout."
  type        = number
  default     = 120
}

variable "lambda_memory_mb" {
  description = "Lambda memory allocation."
  type        = number
  default     = 256
}

variable "lambda_log_retention_days" {
  description = "CloudWatch log retention for the Lambda log group."
  type        = number
  default     = 30
}

variable "queue_visibility_timeout_seconds" {
  description = "SQS visibility timeout. Must be at least 6x the Lambda timeout for ESM-safe redelivery."
  type        = number
  default     = 720
}

variable "queue_message_retention_seconds" {
  description = "How long undelivered messages are retained."
  type        = number
  default     = 345600 # 4 days
}

variable "dlq_max_receive_count" {
  description = "Attempts before a message is moved to the DLQ."
  type        = number
  default     = 5
}

variable "dlq_message_retention_seconds" {
  description = "Retention on the dead-letter queue (longer than the main queue so failures can be inspected)."
  type        = number
  default     = 1209600 # 14 days
}

variable "event_source_accounts" {
  description = "Account IDs allowed to deliver events to the queue via EventBridge (usually the pipeline account itself plus the org management account)."
  type        = list(string)
  default     = []
}

variable "alarm_email" {
  description = "Optional email address subscribed to the alarms SNS topic."
  type        = string
  default     = null
}

variable "tags" {
  description = "Additional tags applied to all resources."
  type        = map(string)
  default     = {}
}