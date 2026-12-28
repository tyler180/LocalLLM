variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "lambda_zip_path" {
  description = "Path to the prebuilt Lambda deployment zip (see Makefile)."
  type        = string
}

variable "dry_run" {
  description = "When true (default) the Lambda logs planned tag writes instead of applying them."
  type        = bool
  default     = true
}

variable "account_env" {
  description = "Map of source AWS account ID to enforced environment tag value (dev/qa/prod)."
  type        = map(string)

  validation {
    condition     = length(var.account_env) > 0
    error_message = "At least one account->environment mapping is required."
  }
  validation {
    condition = alltrue([
      for v in values(var.account_env) : contains(["dev", "qa", "prod"], v)
    ])
    error_message = "Environment values must be one of dev, qa, prod."
  }
}

variable "role_allowlist" {
  description = "Map of account ID to cross-account role name the Lambda may assume."
  type = map(object({
    role_name   = string
    external_id = optional(string)
  }))

  validation {
    condition     = length(var.role_allowlist) > 0
    error_message = "At least one allowlisted role is required."
  }
}

variable "required_tags" {
  description = "Tag keys every resource must carry."
  type        = list(string)
  default     = ["managedby", "createdby"]

  validation {
    condition     = contains(var.required_tags, "managedby") && contains(var.required_tags, "createdby")
    error_message = "required_tags must include managedby and createdby."
  }
}

variable "managedby_default" {
  description = "Value applied to managedby when not requested at creation time."
  type        = string
  default     = "tag-compliance"
}

variable "batch_size" {
  description = "SQS batch size for the event source mapping."
  type        = number
  default     = 10

  validation {
    condition     = var.batch_size >= 1 && var.batch_size <= 10
    error_message = "batch_size must be between 1 and 10."
  }
}

variable "maximum_concurrency" {
  description = "ESM reserved concurrency; hard-capped at 5 by the module."
  type        = number
  default     = 5

  validation {
    condition     = var.maximum_concurrency >= 1 && var.maximum_concurrency <= 5
    error_message = "maximum_concurrency must be between 1 and 5."
  }
}

variable "lambda_memory_mb" {
  type    = number
  default = 256
}

variable "lambda_timeout_seconds" {
  type    = number
  default = 60
}

variable "log_retention_days" {
  type    = number
  default = 30
}

variable "dlq_max_receive_count" {
  description = "Attempts before a message is redriven to the DLQ."
  type        = number
  default     = 5
}

variable "queue_visibility_timeout_seconds" {
  type    = number
  default = 300
}

variable "event_patterns" {
  description = "EventBridge pattern: which CloudTrail events reach the queue."
  type = list(object({
    source     = string
    event_name = string
  }))
  default = [
    { source = "aws.ec2", event_name = "RunInstances" },
    { source = "aws.ec2", event_name = "CreateVolume" },
    { source = "aws.rds", event_name = "CreateDBInstance" },
  ]
}

variable "tags" {
  type    = map(string)
  default = {}
}