variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "aws_region" {
  description = "Region the pipeline runs in."
  type        = string
}

variable "pipeline_account" {
  description = "AWS account ID the pipeline (queue, Lambda) runs in."
  type        = string
}

variable "event_bus_name" {
  description = "EventBridge event bus receiving CloudTrail events (default bus or custom)."
  type        = string
  default     = "default"
}

variable "account_environment" {
  description = "Map of AWS account ID to enforced environment (dev/qa/prod)."
  type        = map(string)
  default     = {}

  validation {
    condition = alltrue([
      for v in values(var.account_environment) : contains(["dev", "qa", "prod"], v)
    ])
    error_message = "Every mapped account must map to dev, qa, or prod."
  }
}

variable "cross_account_roles" {
  description = "Allowlisted map of account ID -> IAM role ARN the pipeline may assume."
  type        = map(string)
  default     = {}
}

variable "managed_by" {
  description = "Value written to the managedby tag."
  type        = string
  default     = "tag-pipeline"
}

variable "dry_run" {
  description = "When true (default), tag mutations are planned but not applied."
  type        = bool
  default     = true
}

variable "max_concurrency" {
  description = "Hard cap on concurrent Lambda executions (also the in-process worker cap). Must be 1..5."
  type        = number
  default     = 5

  validation {
    condition     = var.max_concurrency >= 1 && var.max_concurrency <= 5
    error_message = "max_concurrency must be between 1 and 5."
  }
}

variable "batch_size" {
  description = "SQS batch size per Lambda invocation."
  type        = number
  default     = 10
}

variable "batching_window_seconds" {
  description = "Maximum batching window in seconds."
  type        = number
  default     = 5
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout."
  type        = number
  default     = 120
}

variable "max_receive_count" {
  description = "Redrive attempts before a message moves to the DLQ."
  type        = number
  default     = 4
}

variable "queue_retention_seconds" {
  description = "Retention for the main queue."
  type        = number
  default     = 345600 # 4 days
}

variable "dlq_retention_seconds" {
  description = "Retention for the DLQ."
  type        = number
  default     = 1209600 # 14 days
}

variable "visibility_timeout_seconds" {
  description = "Must exceed the worst-case Lambda runtime (batch * per-message work)."
  type        = number
  default     = 300
}

variable "allowed_regions" {
  description = "Regions where tagging API calls are permitted."
  type        = list(string)
  default     = ["us-east-1"]
}

variable "backlog_age_threshold_seconds" {
  description = "Alarm when the oldest queue message exceeds this age."
  type        = number
  default     = 900
}

variable "alarm_sns_topic_arn" {
  description = "Optional SNS topic for alarm notifications."
  type        = string
  default     = ""
}

variable "lambda_zip_path" {
  description = "Path to a prebuilt Lambda zip (run `make build` at the repo root first). Callers should pass an absolute path; the example under terraform/examples does."
  type        = string

  validation {
    condition     = length(trimspace(var.lambda_zip_path)) > 0
    error_message = "lambda_zip_path is required; run `make build` and pass the resulting zip path."
  }
}