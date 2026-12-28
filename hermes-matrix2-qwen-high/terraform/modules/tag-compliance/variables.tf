variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
  default     = "tag-compliance"
}

variable "env_account_map" {
  description = "Mapping of AWS account IDs to enforced environments (dev/qa/prod). Accounts absent from this map are skipped by the pipeline."
  type        = map(string)

  validation {
    condition     = length(var.env_account_map) > 0
    error_message = "env_account_map must contain at least one account."
  }

  validation {
    condition     = alltrue([for env in values(var.env_account_map) : contains(["dev", "qa", "prod"], env)])
    error_message = "Every environment must be one of dev, qa, prod."
  }
}

variable "required_tags" {
  description = "Tag keys the pipeline enforces (besides environment, which is always enforced from env_account_map)."
  type        = list(string)
  default     = ["managedby", "createdby"]
}

variable "managedby_default" {
  description = "Value applied to the managedby tag when a resource lacks it. Empty means violations are reported but not auto-fixed."
  type        = string
  default     = ""
}

variable "dry_run" {
  description = "When true the Lambda logs tagging plans without writing tags. Enable applying tags only after reviewing dry-run logs."
  type        = bool
  default     = true
}

variable "allowed_role_names" {
  description = "Allowlisted cross-account role names the Lambda may assume in target accounts."
  type        = list(string)
  default     = ["tag-compliance-access"]
}

variable "role_arn_template" {
  description = "Template for cross-account role ARNs; {account} and {role} are substituted."
  type        = string
  default     = "arn:aws:iam::{account}:role/{role}"
}

variable "batch_size" {
  description = "SQS messages fetched per Lambda invocation (event source mapping batch size)."
  type        = number
  default     = 10
}

variable "maximum_concurrency" {
  description = "Maximum concurrent Lambda invocations for this event source mapping; matches the pipeline's internal MAX_INFLIGHT bound."
  type        = number
  default     = 5
}

variable "function_timeout" {
  description = "Lambda timeout in seconds."
  type        = number
  default     = 120
}

variable "memory_size" {
  description = "Lambda memory size in MB."
  type        = number
  default     = 256
}

variable "reserved_concurrent_executions" {
  description = "Hard ceiling on concurrent Lambda executions (account-level guardrail)."
  type        = number
  default     = 5
}

variable "log_retention_days" {
  description = "CloudWatch log group retention in days."
  type        = number
  default     = 14
}

variable "lambda_archive_path" {
  description = "Path to the Lambda deployment zip (build/bootstrap.zip produced by `make package`)."
  type        = string
}

variable "lambda_architecture" {
  description = "Lambda instruction set architecture."
  type        = string
  default     = "arm64"

  validation {
    condition     = contains(["arm64", "x86_64"], var.lambda_architecture)
    error_message = "lambda_architecture must be arm64 or x86_64."
  }
}

variable "queue_visibility_timeout_seconds" {
  description = "SQS visibility timeout; should exceed the Lambda timeout so in-flight work is not redelivered mid-flight."
  type        = number
  default     = 300
}

variable "dlq_max_receive_count" {
  description = "Redrive policy: messages failing this many times move to the DLQ."
  type        = number
  default     = 5
}

variable "dlq_retention_seconds" {
  description = "DLQ message retention (14 days)."
  type        = number
  default     = 1209600
}

variable "external_event_bus_account_ids" {
  description = "Member account IDs allowed to PutEvents onto the central event bus (they forward their CloudTrail-rule-matched events here)."
  type        = list(string)
  default     = []
}

variable "alarm_email" {
  description = "Optional email subscribed to the alarms SNS topic."
  type        = string
  default     = ""
}

variable "tags" {
  description = "Extra tags applied to all resources."
  type        = map(string)
  default     = {}
}