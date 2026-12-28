variable "name" {
  description = "Name prefix for all resources."
  type        = string
}

variable "policy_json" {
  description = <<-EOT
    Tag compliance policy document (JSON). See internal/policy.Config for
    the schema: pipeline_account_id, dry_run, required_tags,
    default_managed_by, account_mappings (account -> environment +
    optional role_arn), cross_account_role_arns allowlist.
  EOT
  type        = string
}

variable "lambda_package_path" {
  description = "Path to the Lambda deployment zip (see scripts/build-lambda.sh)."
  type        = string
}

variable "lambda_source_hash" {
  description = "Hash of the Lambda source used to force redeployment when the package changes."
  type        = string
  default     = ""
}

variable "member_account_ids" {
  description = "AWS account IDs of member accounts whose events are forwarded to this pipeline. Used in the queue policy and for reference."
  type        = list(string)
  default     = []
}

variable "cross_account_role_arns" {
  description = "IAM role ARNs in member accounts the Lambda may assume for tagging. Must match the policy allowlist."
  type        = list(string)
  default     = []
}

variable "lambda_timeout_seconds" {
  type    = number
  default = 120
}

variable "lambda_memory_mb" {
  type    = number
  default = 256
}

variable "lambda_architecture" {
  type    = string
  default = "arm64"
}

variable "log_retention_days" {
  type    = number
  default = 30
}

variable "queue_visibility_timeout_seconds" {
  description = "Must exceed the Lambda timeout so in-flight messages are not redelivered mid-work."
  type        = number
  default     = 300
}

variable "queue_max_receive_count" {
  description = "Redrive attempts before a message moves to the DLQ."
  type        = number
  default     = 4
}

variable "batch_size" {
  description = "SQS batch size for the event source mapping (max 10)."
  type        = number
  default     = 10

  validation {
    condition     = var.batch_size >= 1 && var.batch_size <= 10
    error_message = "batch_size must be between 1 and 10."
  }
}

variable "maximum_concurrency" {
  description = "Hard cap on concurrent Lambda invocations (event source mapping)."
  type        = number
  default     = 5
}

variable "tags" {
  type    = map(string)
  default = {}
}
