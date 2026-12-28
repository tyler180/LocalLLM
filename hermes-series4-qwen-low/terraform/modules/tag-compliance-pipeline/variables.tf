variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string

  validation {
    condition     = can(regex("^[a-z0-9][a-z0-9-]{1,30}$", var.name_prefix))
    error_message = "name_prefix must be 2-31 lowercase alphanumeric/hyphen characters."
  }
}

variable "lambda_zip_path" {
  description = "Path to the Lambda deployment zip (bootstrap binary packaged with archive provider)."
  type        = string
}

variable "lambda_runtime" {
  description = "Lambda runtime. Custom provided artifacts use provided.al2023."
  type        = string
  default     = "provided.al2023"
}

variable "lambda_handler" {
  description = "Lambda handler (ignored for provided runtimes; kept for flexibility)."
  type        = string
  default     = "main"
}

variable "lambda_timeout_seconds" {
  type    = number
  default = 120
}

variable "lambda_memory_mb" {
  type    = number
  default = 256
}

variable "log_retention_days" {
  type    = number
  default = 30
}

variable "account_env_map" {
  description = "Map of source AWS account ID to enforced environment tag value (dev/qa/prod)."
  type        = map(string)

  validation {
    condition = alltrue([
      for env in values(var.account_env_map) : contains(["dev", "qa", "prod"], env)
    ])
    error_message = "Every account_env_map value must be dev, qa, or prod."
  }
}

variable "allowed_role_arns" {
  description = "Cross-account role ARN allowlist. Supports * wildcards per ARN segment, e.g. arn:aws:iam::*:role/TagComplianceRole."
  type        = list(string)
  default     = []
}

variable "required_tags" {
  description = "Tag keys every created resource must carry."
  type        = list(string)
  default     = ["managedby", "createdby"]
}

variable "managedby_value" {
  description = "Default value for the managedby tag when absent."
  type        = string
  default     = "tag-compliance-pipeline"
}

variable "dry_run" {
  description = "When true the Lambda logs intended tag mutations without applying them."
  type        = bool
  default     = true
}

variable "max_concurrency" {
  description = "Reserved concurrency for the Lambda function. The pipeline also caps in-batch workers at 5."
  type        = number
  default     = 5

  validation {
    condition     = var.max_concurrency >= 1 && var.max_concurrency <= 5
    error_message = "max_concurrency must be between 1 and 5."
  }
}

variable "batch_size" {
  description = "SQS event source mapping batch size."
  type        = number
  default     = 10
}

variable "queue_visibility_timeout_seconds" {
  description = "Must exceed the Lambda timeout so in-flight messages are not redelivered mid-processing."
  type        = number
  default     = 360
}

variable "queue_retention_seconds" {
  type    = number
  default = 1209600 # 14 days
}

variable "max_receive_count" {
  description = "Redrive policy: messages failing this many times move to the DLQ."
  type        = number
  default     = 5
}

variable "event_sources" {
  description = "EventBridge event sources to route (aws.ec2, aws.rds, ...)."
  type        = list(string)
  default     = ["aws.ec2", "aws.rds"]
}

variable "event_names" {
  description = "CloudTrail event names to route into the pipeline."
  type        = list(string)
  default     = ["RunInstances", "CreateVolume", "CreateDBInstance"]
}

variable "alarm_email" {
  description = "Optional email subscription for the DLQ/alarm SNS topic. Leave null to skip SNS entirely."
  type        = string
  default     = null
}

variable "tags" {
  type    = map(string)
  default = {}
}
