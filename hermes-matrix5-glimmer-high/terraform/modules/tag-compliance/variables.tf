variable "name_prefix" {
  description = "Prefix for all resources created by this module (e.g. \"tag-compliance\")."
  type        = string
  default     = "tag-compliance"

  validation {
    condition     = length(var.name_prefix) > 0 && length(var.name_prefix) <= 32
    error_message = "name_prefix must be 1-32 characters."
  }
}

variable "dry_run" {
  description = "When true (default), the Lambda logs what it would tag but never calls a tagging API."
  type        = bool
  default     = true
}

variable "managed_by" {
  description = "Value written to the managedby tag."
  type        = string
  default     = "tag-compliance"
}

variable "execution_account_id" {
  description = "Account ID running the Lambda. Resources in this account are tagged with the execution role; other accounts use role_by_account."
  type        = string
  default     = ""

  validation {
    condition     = var.execution_account_id == "" || can(regex("^\\d{12}$", var.execution_account_id))
    error_message = "execution_account_id must be empty or a 12-digit account ID."
  }
}

variable "account_environments" {
  description = "Map of source account ID to environment (dev, qa or prod). Only mapped accounts are tagged; unmapped accounts are reported as batch-item failures."
  type        = map(string)
  default     = {}

  validation {
    condition = alltrue([
      for account, env in var.account_environments :
      can(regex("^\\d{12}$", account)) && contains(["dev", "qa", "prod"], env)
    ])
    error_message = "account_environments keys must be 12-digit account IDs and values must be dev, qa or prod."
  }
}

variable "role_by_account" {
  description = "Allowlist: map of source account ID to the single IAM role ARN the Lambda may assume in that account."
  type        = map(string)
  default     = {}

  validation {
    condition = alltrue([
      for account, arn in var.role_by_account :
      can(regex("^\\d{12}$", account)) && can(regex("^arn:aws:iam::\\d{12}:role/.+", arn))
    ])
    error_message = "role_by_account keys must be 12-digit account IDs and values must be IAM role ARNs."
  }
}

variable "allowed_regions" {
  description = "When non-empty, only events from these regions are tagged."
  type        = list(string)
  default     = []
}

variable "lambda_zip_path" {
  description = "Path to the built Lambda zip (built by scripts/build.sh, containing a bootstrap binary). If the file does not exist, source_code_hash is omitted so terraform validate still succeeds; plan/apply requires the built artifact."
  type        = string
  default     = "build/tag-compliance.zip"
}

variable "lambda_handler" {
  description = "Lambda handler (bootstrap for the Go custom runtime)."
  type        = string
  default     = "bootstrap"
}

variable "lambda_runtime" {
  description = "Lambda runtime for the Go binary."
  type        = string
  default     = "provided.al2023"
}

variable "lambda_timeout_seconds" {
  type    = number
  default = 60

  validation {
    condition     = var.lambda_timeout_seconds >= 10 && var.lambda_timeout_seconds <= 300
    error_message = "lambda_timeout_seconds must be between 10 and 300."
  }
}

variable "lambda_memory_mb" {
  type    = number
  default = 128
}

variable "event_source_batch_size" {
  description = "SQS records per Lambda invocation."
  type        = number
  default     = 10

  validation {
    condition     = var.event_source_batch_size >= 1 && var.event_source_batch_size <= 10000
    error_message = "event_source_batch_size must be between 1 and 10000."
  }
}

variable "event_source_max_concurrency" {
  description = "Maximum concurrent Lambda invocations from the event source mapping (and the in-handler record concurrency is separately capped at 5)."
  type        = number
  default     = 5

  validation {
    condition     = var.event_source_max_concurrency >= 1 && var.event_source_max_concurrency <= 5
    error_message = "event_source_max_concurrency must be between 1 and 5."
  }
}

variable "sqs_visibility_timeout_seconds" {
  description = "Must exceed the Lambda timeout so a retried message is not redelivered while an invocation is still running."
  type        = number
  default     = 180
}

variable "sqs_max_receive_count" {
  description = "Deliveries before a message moves to the DLQ."
  type        = number
  default     = 3
}

variable "sqs_message_retention_seconds" {
  type    = number
  default = 1209600 # 14 days
}

variable "dlq_message_retention_seconds" {
  type    = number
  default = 1209600 # 14 days
}

variable "log_retention_days" {
  type    = number
  default = 30
}

variable "alarm_action_arns" {
  description = "Notification ARNs (e.g. an SNS topic) for CloudWatch alarms. Empty means alarms are created without actions."
  type        = list(string)
  default     = []
}

variable "create_target_role" {
  description = "When true, create an assumable TagCompliance role in this (target) account trusting execution_account_id. Deploy with create_target_role=true in each target account, with a provider for that account; the role ARN then goes into role_by_account in the central account."
  type        = bool
  default     = false
}

variable "target_role_name" {
  type    = string
  default = "TagComplianceRole"
}

variable "allow_same_account_tagging" {
  description = "Grant the Lambda execution role EC2/RDS tagging permissions so it can tag resources in its own account. Disable when the Lambda only ever assumes roles in other accounts."
  type        = bool
  default     = true
}
