variable "name_prefix" {
  description = "Prefix for all created resource names."
  type        = string
  default     = "tag-compliance"
}

variable "handler_account_id" {
  description = "Account ID the Lambda runs in. Events from this account use the Lambda's own credentials."
  type        = string
}

variable "environment_by_account" {
  description = "Map of source account ID to enforced environment (dev, qa or prod). Accounts absent from this map are rejected by the Lambda."
  type        = map(string)
}

variable "role_arn_by_account" {
  description = "Allowlist of cross-account roles: source account ID -> role ARN the Lambda may assume in that account. Only these roles are ever assumed."
  type        = map(string)
  default     = {}
}

variable "managed_by" {
  description = "Value written to the managedby tag."
  type        = string
  default     = "tag-compliance-pipeline"
}

variable "dry_run" {
  description = "When true the Lambda computes and logs would-be tags but never calls a tagging API."
  type        = bool
  default     = true
}

variable "lambda_artifact_path" {
  description = "Path to the built Lambda zip (see scripts/build.sh). The zip must contain a `bootstrap` binary for the provided.al2023 runtime."
  type        = string
}

variable "lambda_memory_mb" {
  type    = number
  default = 256
}

variable "lambda_timeout_seconds" {
  type    = number
  default = 60
}

variable "sqs_batch_size" {
  description = "Maximum number of SQS messages per Lambda invocation."
  type        = number
  default     = 10
}

variable "sqs_maximum_batching_window_seconds" {
  type    = number
  default = 5
}

variable "queue_visibility_timeout_seconds" {
  description = "Must be at least 6x the Lambda timeout so a slow invocation does not redeliver a message mid-flight."
  type        = number
  default     = 360
}

variable "max_receive_count" {
  description = "Deliveries before a message is moved to the DLQ."
  type        = number
  default     = 5
}

variable "alarm_enabled" {
  type    = bool
  default = true
}

variable "alarm_sns_topic_arn" {
  description = "Optional SNS topic for CloudWatch alarms. When empty, alarms are created with no action (visible in CloudWatch only)."
  type        = string
  default     = ""
}

variable "dlq_alarm_threshold" {
  description = "DLQ visible-message count at or above which the DLQ alarm fires."
  type        = number
  default     = 1
}
