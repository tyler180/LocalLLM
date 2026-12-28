variable "name_prefix" {
  type        = string
  default     = "tag-compliance"
  description = "Prefix for queue, function and role names."
}

variable "lambda_zip_path" {
  type        = string
  description = "Path to the Lambda deployment zip (built by scripts/build.sh)."
}

variable "lambda_handler" {
  type    = string
  default = "bootstrap"
}

variable "lambda_timeout" {
  type    = number
  default = 60
}

variable "lambda_memory_size" {
  type    = number
  default = 128
}

variable "batch_size" {
  type    = number
  default = 10
}

variable "maximum_batching_window_in_seconds" {
  type    = number
  default = 5
}

variable "max_concurrency" {
  type        = number
  default     = 5
  description = "Lambda event-source scaling cap. The handler also enforces the same bound in-process."
}

variable "max_receive_count" {
  type        = number
  default     = 3
  description = "SQS redrive: messages move to the DLQ after this many receives."
}

variable "visibility_timeout_seconds" {
  type        = number
  default     = 120
  description = "Must exceed the Lambda timeout so a slow invocation is not redelivered early."
}

variable "account_environment_map" {
  type        = map(string)
  description = "Source account ID -> environment (dev|qa|prod). Unmapped accounts are never tagged."
}

variable "cross_account_roles" {
  type        = map(string)
  description = "Source account ID -> role ARN the Lambda may assume in that account."
}

variable "source_account_ids" {
  type        = list(string)
  default     = []
  description = "Accounts whose EventBridge rules send to this queue (documented for operators; enforcement is via source_rule_arns)."
}

variable "source_rule_arns" {
  type        = list(string)
  default     = []
  description = "EventBridge rule ARNs (from source-account deployments) allowed to SendMessage. Empty = no queue policy yet (two-phase deploy)."
}

variable "managed_by" {
  type    = string
  default = "tag-compliance"
}

variable "dry_run" {
  type        = bool
  default     = true
  description = "When true the Lambda computes tags but never calls CreateTags/AddTagsToResource."
}

variable "alarm_actions" {
  type        = list(string)
  default     = []
  description = "ARNs (e.g. SNS topics) for CloudWatch alarms."
}
