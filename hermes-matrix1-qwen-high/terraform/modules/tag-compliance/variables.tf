variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
  default     = "tag-compliance"
}

variable "lambda_zip_path" {
  description = "Path to the built Lambda deployment zip (see Makefile `make package`)."
  type        = string
}

variable "environment_account_map" {
  description = "Map of AWS account ID to environment name (dev/qa/prod)."
  type        = map(string)
  default = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }
}

variable "allowed_role_arns" {
  description = "Cross-account role ARNs trusted as createdby sources. Empty list allows any role (not recommended)."
  type        = list(string)
  default     = []
}

variable "managed_by_default" {
  description = "Default value for the managedby tag when the caller supplies none."
  type        = string
  default     = "platform-team"
}

variable "dry_run" {
  description = "When true (default), the pipeline evaluates and logs but never writes tags."
  type        = bool
  default     = true
}

variable "skip_asg_managed" {
  description = "Skip instances tagged aws:autoscaling:groupName (Auto Scaling managed)."
  type        = bool
  default     = true
}

variable "log_level" {
  description = "Lambda log level: debug|info|warn|error."
  type        = string
  default     = "info"
}

variable "max_receive_count" {
  description = "SQS redrive attempts before messages move to the DLQ."
  type        = number
  default     = 5
}

variable "visibility_timeout" {
  description = "SQS visibility timeout in seconds. Should exceed the Lambda timeout."
  type        = number
  default     = 300
}

variable "batch_size" {
  description = "SQS batch size for the Lambda event source mapping."
  type        = number
  default     = 10
}

variable "lambda_timeout" {
  description = "Lambda timeout in seconds."
  type        = number
  default     = 120
}

variable "lambda_memory" {
  description = "Lambda memory in MB."
  type        = number
  default     = 256
}

variable "reserved_concurrency" {
  description = "Reserved concurrency for the Lambda function. Bounds total pipeline concurrency across batches."
  type        = number
  default     = 5
}

variable "log_retention_days" {
  description = "CloudWatch log retention for the Lambda log group."
  type        = number
  default     = 30
}

variable "alarm_email" {
  description = "Optional email endpoint for DLQ/error alarms. Leave empty to skip SNS notification."
  type        = string
  default     = ""
}

variable "tags" {
  description = "Extra tags applied to all resources."
  type        = map(string)
  default     = {}
}