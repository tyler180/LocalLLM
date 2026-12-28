variable "name_prefix" {
  description = "Prefix for all created resources, e.g. \"tag-compliance\"."
  type        = string
  default     = "tag-compliance"
}

variable "managed_by" {
  description = "Value written as the managedby tag. Required."
  type        = string
}

variable "dry_run" {
  description = "When true (default) the Lambda logs what it would tag and makes no tagging calls. Set to false only after validating in dry-run."
  type        = bool
  default     = true
}

variable "execution_account_id" {
  description = "Account running the Lambda. Events from this account use the task role; other accounts require an allowlisted role."
  type        = string
  default     = ""
}

variable "environment_account_mappings" {
  description = "Map of source account ID -> environment (dev|qa|prod). Accounts absent from this map are reported as batch-item failures."
  type        = map(string)
  default     = {}
}

variable "role_account_mappings" {
  description = "Map of source account ID -> role ARN to assume in that account. Only listed roles are ever assumed (allowlist)."
  type        = map(string)
  default     = {}
}

variable "lambda_package_path" {
  description = "Path to the built Lambda zip (bootstrap binary) relative to the root module, produced by scripts/build.sh or make build."
  type        = string
  default     = "lambda.zip"
}

variable "function_timeout_seconds" {
  description = "Lambda timeout. The SQS visibility timeout is set to 6x this value."
  type        = number
  default     = 60
}

variable "function_memory_mb" {
  type    = number
  default = 512
}

variable "max_receive_count" {
  description = "SQS redrive: after this many receives without deletion, messages move to the DLQ."
  type        = number
  default     = 3
}

variable "alarm_sns_topic_arn" {
  description = "Optional SNS topic for CloudWatch alarms. If empty, alarms are created without actions."
  type        = string
  default     = ""
}

variable "tags" {
  description = "Tags applied to resources that support them."
  type        = map(string)
  default     = {}
}
