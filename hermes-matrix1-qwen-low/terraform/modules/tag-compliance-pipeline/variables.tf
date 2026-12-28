variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
}

variable "account_environment" {
  description = "Map of AWS account id -> logical environment (dev/qa/prod). Drives the enforced environment tag."
  type        = map(string)

  validation {
    condition     = length(var.account_environment) > 0
    error_message = "account_environment must map at least one account."
  }
  validation {
    condition     = alltrue([for e in values(var.account_environment) : contains(["dev", "qa", "prod"], e)])
    error_message = "environments must be one of dev, qa, prod."
  }
}

variable "allowed_cross_account_roles" {
  description = "Map of account id -> list of role ARNs the pipeline may assume to apply tags in that account."
  type        = map(list(string))
  default     = {}
}

variable "target_role_name" {
  description = "IAM role name the Lambda assumes in each target account."
  type        = string
  default     = "aws-tag-compliance-role"
}

variable "create_tagger_role" {
  description = "Create the target-account tagger role in the deployed account (useful for same-account or hub-spoke setups where this stack also owns target accounts)."
  type        = bool
  default     = false
}

variable "trusted_principal_arns" {
  description = "Principal ARNs allowed to assume the tagger role (when create_tagger_role = true)."
  type        = list(string)
  default     = []
}

variable "dry_run" {
  description = "Run the pipeline in dry-run mode (log decisions, never call tagging APIs). Default true."
  type        = bool
  default     = true
}

variable "required_tags" {
  description = "Tag keys every managed resource must carry."
  type        = list(string)
  default     = ["managedby", "createdby"]
}

variable "event_names" {
  description = "CloudTrail event names the EventBridge rule forwards."
  type        = list(string)
  default     = ["RunInstances", "CreateVolume", "CreateDBInstance"]
}

variable "event_sources" {
  description = "CloudTrail event source prefixes to filter on."
  type        = list(string)
  default     = ["aws.ec2", "aws.rds"]
}

variable "max_concurrency" {
  description = "Lambda reserved concurrency AND event source mapping bound. Capped at 5 by the architecture contract."
  type        = number
  default     = 5

  validation {
    condition     = var.max_concurrency >= 1 && var.max_concurrency <= 5
    error_message = "max_concurrency must be between 1 and 5."
  }
}

variable "batch_size" {
  description = "SQS batch size for the event source mapping."
  type        = number
  default     = 10
}

variable "dlq_max_receive_count" {
  description = "Receive count after which the redrive policy dead-letters a message."
  type        = number
  default     = 5
}

variable "queue_visibility_timeout" {
  description = "SQS visibility timeout in seconds; should exceed the Lambda timeout."
  type        = number
  default     = 300
}

variable "lambda_timeout" {
  description = "Lambda timeout in seconds."
  type        = number
  default     = 120
}

variable "lambda_memory" {
  description = "Lambda memory in MB."
  type        = number
  default     = 256
}

variable "log_retention_days" {
  description = "CloudWatch log retention."
  type        = number
  default     = 30
}

variable "lambda_package_path" {
  description = "Optional path to a prebuilt deployment zip. When null the module zips ./build/tag-compliance (see Makefile)."
  type        = string
  default     = null
}

variable "alarm_email" {
  description = "Optional email subscription for alarms (creates an SNS topic)."
  type        = string
  default     = null
}

variable "tags" {
  type    = map(string)
  default = {}
}
