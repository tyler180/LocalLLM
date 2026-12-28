variable "project_name" {
  description = "Project prefix used for all resource names."
  type        = string

  validation {
    condition     = can(regex("^[a-z][a-z0-9-]{1,30}$", var.project_name))
    error_message = "project_name must be lowercase alphanumeric with dashes."
  }
}

variable "environment" {
  description = "Deployment environment label for this pipeline instance (e.g. org, prod-infra)."
  type        = string
  default     = "main"
}

variable "lambda_zip_path" {
  description = "Path to the Lambda deployment zip (build with `make build`)."
  type        = string
}

variable "lambda_architecture" {
  description = "Lambda CPU architecture."
  type        = string
  default     = "arm64"

  validation {
    condition     = contains(["arm64", "x86_64"], var.lambda_architecture)
    error_message = "lambda_architecture must be arm64 or x86_64."
  }
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout. Keep well above the SQS visibility timeout."
  type        = number
  default     = 120
}

variable "lambda_memory_mb" {
  description = "Lambda memory size."
  type        = number
  default     = 256
}

variable "reserved_concurrency" {
  description = "Hard cap on concurrent Lambda executions (also applied to the event source mapping and the in-process worker pool)."
  type        = number
  default     = 5

  validation {
    condition     = var.reserved_concurrency >= 1 && var.reserved_concurrency <= 50
    error_message = "reserved_concurrency must be between 1 and 50."
  }
}

variable "batch_size" {
  description = "SQS polling batch size. Smaller batches reduce the blast radius of partial failures."
  type        = number
  default     = 5
}

variable "maximum_batching_window_seconds" {
  description = "Event source mapping batching window. 0 processes immediately."
  type        = number
  default     = 0
}

variable "function_response_types" {
  description = "ESM response types. ReportBatchItemFailures enables partial batch failure reporting."
  type        = list(string)
  default     = ["ReportBatchItemFailures"]
}

variable "visibility_timeout_seconds" {
  description = "SQS visibility timeout. Must exceed the Lambda timeout so a message is not redriven while still in flight."
  type        = number
  default     = 300
}

variable "message_retention_seconds" {
  description = "SQS message retention (default 14 days)."
  type        = number
  default     = 1209600
}

variable "max_receive_count" {
  description = "Redrive policy: messages received this many times move to the DLQ."
  type        = number
  default     = 5
}

variable "dry_run" {
  description = "Pipeline dry-run mode (default true): plan and log tagging actions without calling AWS tagging APIs."
  type        = bool
  default     = true
}

variable "pipeline_account" {
  description = "AWS account running the pipeline. Defaults to the deploying account."
  type        = string
  default     = null
}

variable "account_environment_mappings" {
  description = "Map of environment name to list of member account IDs. Every account emitting events must appear in exactly one environment."
  type        = map(list(string))

  validation {
    condition     = length(var.account_environment_mappings) > 0
    error_message = "At least one environment mapping is required."
  }
}

variable "cross_account_role_arns" {
  description = "Allowlisted cross-account roles keyed by target account ID. The Lambda may only assume these roles (enforced in code and in IAM)."
  type        = map(string)
  default     = {}
}

variable "default_managedby" {
  description = "Value applied to the managedby tag."
  type        = string
  default     = "tag-compliance-pipeline"
}

variable "required_tags" {
  description = "Tag keys enforced on every created resource."
  type        = list(string)
  default     = ["managedby", "createdby"]
}

variable "event_bus_name" {
  description = "EventBridge event bus the creation events arrive on. Use a custom bus for the multi-account topology (member accounts forward their CloudTrail-matched events to it)."
  type        = string
  default     = "default"
}

variable "cross_account_event_sources" {
  description = "Member account IDs allowed to putEvents on the central event bus (multi-account topology). Empty disables the bus policy."
  type        = list(string)
  default     = []
}

variable "log_retention_days" {
  description = "CloudWatch log retention for the Lambda log group."
  type        = number
  default     = 90
}

variable "alarm_sns_topic_arn" {
  description = "Optional SNS topic arn for alarm notifications."
  type        = string
  default     = null
}

variable "tags" {
  description = "Tags applied to all created resources."
  type        = map(string)
  default     = {}
}
