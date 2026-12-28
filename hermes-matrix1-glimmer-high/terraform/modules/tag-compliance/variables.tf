terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

variable "name_prefix" {
  type        = string
  default     = "tag-compliance"
  description = "Prefix for created resources."
}

variable "event_bus_name" {
  type        = string
  default     = "default"
  description = "EventBridge event bus that receives CloudTrail events."
}

variable "source_account_ids" {
  type        = list(string)
  default     = []
  description = "Workload account IDs whose CloudTrail events may be delivered to the central bus / queue. Used in the event bus and queue policies."
}

variable "account_environments" {
  type        = map(string)
  description = "Account ID -> environment (dev|qa|prod). Passed to the Lambda as ACCOUNT_ENVIRONMENTS JSON."
}

variable "trusted_roles" {
  type        = map(string)
  description = "Account ID -> IAM role ARN the Lambda may assume in that account for tagging. Passed as TRUSTED_ROLES JSON and enforced in the Lambda IAM policy."
}

variable "managed_by" {
  type        = string
  default     = "tag-compliance"
  description = "Value written to the managedby tag."
}

variable "dry_run" {
  type        = bool
  default     = true
  description = "When true the Lambda reads and logs only; it never writes tags. Set false only after validating dry-run logs."
}

variable "lambda_zip_path" {
  type        = string
  description = "Path to the packaged Lambda zip (see scripts/build.sh; the zip contains a single `bootstrap` binary for provided.al2023)."
}

variable "lambda_runtime" {
  type    = string
  default = "provided.al2023"
}

variable "lambda_architectures" {
  type    = list(string)
  default = ["arm64"]
}

variable "lambda_timeout_seconds" {
  type    = number
  default = 60
}

variable "lambda_memory_size" {
  type    = number
  default = 256
}

variable "batch_size" {
  type        = number
  default     = 10
  description = "SQS records per Lambda invocation."
}

variable "maximum_batching_window_seconds" {
  type    = number
  default = 5
}

variable "visibility_timeout_seconds" {
  type        = number
  default     = 300
  description = "Must be at least 6x the Lambda timeout so a slow invocation is not redelivered while still running."
}

variable "message_retention_seconds" {
  type    = number
  default = 345600
}

variable "max_receive_count" {
  type        = number
  default     = 3
  description = "Deliveries before a message is moved to the DLQ."
}

variable "dlq_message_retention_seconds" {
  type    = number
  default = 1209600
}

variable "log_retention_days" {
  type    = number
  default = 30
}

variable "enable_alarms" {
  type    = bool
  default = true
}

variable "alarm_topic_arn" {
  type        = string
  default     = ""
  description = "SNS topic for alarm actions. Empty means alarms are created without actions (inspect in CloudWatch)."
}

variable "tags" {
  type    = map(string)
  default = {}
}
