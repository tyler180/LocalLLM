variable "name" {
  description = "Name prefix for all resources."
  type        = string
}

variable "lambda_account_id" {
  description = "AWS account ID hosting the pipeline (Lambda, queue, EventBridge rule)."
  type        = string
}

variable "default_environment" {
  description = "Environment applied when no account mapping matches."
  type        = string
  default     = "dev"
}

variable "account_environments" {
  description = "Map of AWS account ID to environment (dev/qa/prod)."
  type        = map(string)
  default     = {}
}

variable "cross_account_role_arns" {
  description = "Allowlisted cross-account role ARNs the Lambda may assume to tag resources."
  type        = list(string)
  default     = []
}

variable "cross_account_role_accounts" {
  description = "Map of cross-account role ARN to the member account ID it belongs to."
  type        = map(string)
  default     = {}
}

variable "managedby_value" {
  description = "Value written to the managedby tag."
  type        = string
  default     = "tag-compliance-pipeline"
}

variable "dry_run" {
  description = "Run the Lambda in dry-run mode (log intended tags, never call CreateTags)."
  type        = bool
  default     = true
}

variable "max_concurrency" {
  description = "Reserved and in-batch concurrency bound for the Lambda."
  type        = number
  default     = 5
}

variable "batch_size" {
  description = "SQS event source mapping batch size."
  type        = number
  default     = 10
}

variable "max_receive_count" {
  description = "How many times a message may fail before moving to the DLQ."
  type        = number
  default     = 4
}

variable "queue_retention_seconds" {
  type    = number
  default = 345600 # 4 days
}

variable "log_retention_days" {
  type    = number
  default = 30
}

variable "alarm_email" {
  description = "Optional email subscribed to the alarm SNS topic. Empty disables the subscription."
  type        = string
  default     = ""
}

variable "tags" {
  type    = map(string)
  default = {}
}