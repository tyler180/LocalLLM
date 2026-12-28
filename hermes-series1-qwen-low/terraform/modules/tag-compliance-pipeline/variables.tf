variable "name" {
  description = "Base name for all resources."
  type        = string
  default     = "tag-compliance"
}

variable "dry_run" {
  description = "When true (default), the Lambda logs intended tag actions without calling tagging APIs."
  type        = bool
  default     = true
}

variable "account_env_map" {
  description = "Map of AWS account IDs to their environment (dev/qa/prod)."
  type        = map(string)
  default = {
    "111111111111" = "dev"
    "222222222222" = "prod"
  }
}

variable "managed_by_default" {
  description = "Default value for the managedby tag when the creating request does not supply one."
  type        = string
  default     = "tag-compliance-pipeline"
}

variable "role_allowlist" {
  description = "IAM role ARNs (exact or trailing-* patterns) the Lambda may assume in member accounts."
  type        = list(string)
  default     = []
}

variable "max_concurrency" {
  description = "Maximum number of events processed concurrently inside one Lambda invocation."
  type        = number
  default     = 5
}

variable "lambda_zip_path" {
  description = "Path to the packaged Lambda deployment zip (see Makefile: make package)."
  type        = string
}

variable "lambda_architecture" {
  description = "Lambda architecture (arm64 or x86_64); must match the build in the zip."
  type        = string
  default     = "arm64"
  validation {
    condition     = contains(["arm64", "x86_64"], var.lambda_architecture)
    error_message = "lambda_architecture must be arm64 or x86_64."
  }
}

variable "reserved_concurrency" {
  description = "Lambda reserved concurrency. Keep at or below 5 so total in-flight work stays bounded."
  type        = number
  default     = 5
}

variable "event_names" {
  description = "CloudTrail eventNames the EventBridge rule forwards."
  type        = list(string)
  default     = ["RunInstances", "CreateVolume", "CreateDBInstance"]
}

variable "event_sources" {
  description = "CloudTrail eventSources the EventBridge rule forwards."
  type        = list(string)
  default     = ["aws.ec2", "aws.rds"]
}

variable "queue_retention_seconds" {
  description = "Visibility/retention window for the main queue."
  type        = number
  default     = 300
}

variable "max_receive_count" {
  description = "Deliveries before a message is redriven to the DLQ."
  type        = number
  default     = 4
}

variable "dlq_retention_seconds" {
  description = "Retention of messages on the DLQ."
  type        = number
  default     = 1209600 # 14 days
}

variable "log_retention_days" {
  description = "CloudWatch log retention for the Lambda log group."
  type        = number
  default     = 30
}

variable "alarm_sns_topic_arn" {
  description = "Optional SNS topic arn for alarm notifications."
  type        = string
  default     = null
}

variable "tags" {
  type        = map(string)
  default     = {}
  description = "Extra tags applied to all resources."
}
