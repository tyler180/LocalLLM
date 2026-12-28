variable "name" {
  description = "Base name for all resources created by this module."
  type        = string

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$", var.name))
    error_message = "name must be lowercase alphanumeric with hyphens, 3-63 characters."
  }
}

variable "tags" {
  description = "Tags applied to all module resources."
  type        = map(string)
  default     = {}
}

# ---------------------------------------------------------------------------
# Pipeline policy (consumed by the Lambda through environment variables)
# ---------------------------------------------------------------------------

variable "managed_by" {
  description = "Value enforced for the 'managedby' tag."
  type        = string
}

variable "account_environments" {
  description = "Map of AWS account ID to the environment it belongs to (dev, qa, prod). Accounts absent from this map are skipped."
  type        = map(string)

  validation {
    condition = alltrue([
      for account, env in var.account_environments : contains(["dev", "qa", "prod"], env)
    ])
    error_message = "Every account must map to one of: dev, qa, prod."
  }
}

variable "account_roles" {
  description = "Map of AWS account ID to the IAM role ARN the pipeline assumes to tag resources in that account. Accounts without an entry are tagged with the pipeline's own credentials."
  type        = map(string)
  default     = {}
}

variable "allowed_role_patterns" {
  description = "Glob patterns (supporting '*') that account_roles ARNs must match. Enforced both here and inside the Lambda."
  type        = list(string)
  default     = ["arn:aws:iam::*:role/OrganizationAccountAccessRole", "arn:aws:iam::*:role/*"]
}

variable "dry_run" {
  description = "When true (default) the pipeline plans tags but never writes them."
  type        = bool
  default     = true
}

variable "max_concurrency" {
  description = "Maximum messages processed concurrently inside one Lambda invocation."
  type        = number
  default     = 5

  validation {
    condition     = var.max_concurrency >= 1 && var.max_concurrency <= 1000
    error_message = "max_concurrency must be between 1 and 1000."
  }
}

variable "dedup_ttl_seconds" {
  description = "TTL of the in-memory deduplication cache."
  type        = number
  default     = 900
}

variable "dedup_max_entries" {
  description = "Maximum entries in the in-memory deduplication cache (LRU eviction beyond this)."
  type        = number
  default     = 10000
}

# ---------------------------------------------------------------------------
# Event filtering
# ---------------------------------------------------------------------------

variable "event_sources" {
  description = "CloudTrail event sources matched by the EventBridge rule."
  type        = list(string)
  default     = ["aws.ec2", "aws.rds"]
}

variable "event_names" {
  description = "CloudTrail event names matched by the EventBridge rule."
  type        = list(string)
  default     = ["RunInstances", "CreateVolume", "CreateDBInstance"]
}

# ---------------------------------------------------------------------------
# Lambda packaging
# ---------------------------------------------------------------------------

variable "lambda_function_name" {
  description = "Name of the Lambda function. Required when lambda_filename or lambda_s3_bucket is set; otherwise a name is derived from var.name."
  type        = string
  default     = null
}

variable "lambda_filename" {
  description = "Local path to the deployment zip (see scripts/build.sh). Mutually exclusive with lambda_s3_bucket."
  type        = string
  default     = null
}

variable "lambda_s3_bucket" {
  description = "S3 bucket holding the deployment zip. Mutually exclusive with lambda_filename."
  type        = string
  default     = null
}

variable "lambda_s3_key" {
  description = "S3 key of the deployment zip."
  type        = string
  default     = null
}

variable "lambda_architecture" {
  description = "Lambda instruction set architecture (arm64 recommended; scripts/build.sh builds for it)."
  type        = string
  default     = "arm64"

  validation {
    condition     = contains(["arm64", "x86_64"], var.lambda_architecture)
    error_message = "lambda_architecture must be arm64 or x86_64."
  }
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout. Must exceed the SQS visibility timeout."
  type        = number
  default     = 120
}

variable "lambda_memory_mb" {
  description = "Lambda memory size in MB."
  type        = number
  default     = 256
}

variable "lambda_log_retention_days" {
  description = "CloudWatch log group retention."
  type        = number
  default     = 30
}

# ---------------------------------------------------------------------------
# Queue / ESM tuning
# ---------------------------------------------------------------------------

variable "queue_visibility_timeout_seconds" {
  description = "SQS visibility timeout. Must be at least 6x the Lambda timeout for long polling safety; the module validates this."
  type        = number
  default     = 720
}

variable "queue_max_receive_count" {
  description = "Receive count at which a message is moved to the DLQ."
  type        = number
  default     = 5
}

variable "queue_retention_seconds" {
  description = "Message retention on the main queue."
  type        = number
  default     = 345600 # 4 days
}

variable "dlq_retention_seconds" {
  description = "Message retention on the DLQ. Keep long: DLQ messages are the recovery path."
  type        = number
  default     = 1209600 # 14 days
}

variable "esm_batch_size" {
  description = "SQS batch size for the event source mapping."
  type        = number
  default     = 10

  validation {
    condition     = var.esm_batch_size >= 1 && var.esm_batch_size <= 10
    error_message = "esm_batch_size must be between 1 and 10 (SQS limit)."
  }
}

variable "esm_maximum_concurrency" {
  description = "Reserved concurrent executions for the Lambda function, bounding how many event source mapping invocations run at once."
  type        = number
  default     = 5
}

# ---------------------------------------------------------------------------
# Alarms
# ---------------------------------------------------------------------------

variable "alarm_sns_topic_arn" {
  description = "Optional SNS topic arn alarm notifications are sent to."
  type        = string
  default     = null
}

variable "alarm_ok_to_missing_data" {
  description = "Treat missing alarm data as OK (avoids paging during low traffic)."
  type        = bool
  default     = true
}