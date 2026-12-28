variable "name_prefix" {
  description = "Prefix for all resources, e.g. \"tag-compliance\"."
  type        = string
  default     = "tag-compliance"
}

variable "central_account_id" {
  description = "Account ID that owns the EventBridge rule, SQS queue and Lambda."
  type        = string
}

variable "source_account_ids" {
  description = "Account IDs whose CloudTrail events are tagged. Each must have an entry in account_environment_map and (unless it is the central account) in cross_account_roles."
  type        = list(string)
}

variable "account_environment_map" {
  description = "Source account ID -> environment. Values must be dev, qa or prod."
  type        = map(string)

  validation {
    condition = alltrue([
      for k, v in var.account_environment_map : contains(["dev", "qa", "prod"], v)
    ])
    error_message = "account_environment_map values must be one of: dev, qa, prod."
  }
}

variable "cross_account_roles" {
  description = "Source account ID -> role name to allow the Lambda to assume. The module sets the allowlist environment variable and scopes sts:AssumeRole to these ARNs. Create the roles themselves with terraform/modules/tag-compliance-role, deployed in each source account."
  type        = map(string)
  default     = {}
}

variable "lambda_zip_path" {
  description = "Path to the packaged Lambda zip (see scripts/build.sh). Relative to the root module when used from examples/complete."
  type        = string
}

variable "lambda_environment" {
  description = "Extra Lambda environment variables. The module sets dry-run/mapping/allowlist variables itself; do not set those keys here."
  type        = map(string)
  default     = {}
}

variable "dry_run" {
  description = "When true (default) the Lambda computes tag plans and logs them without calling tagging APIs."
  type        = bool
  default     = true
}

variable "managed_by" {
  description = "Value for the required managedby tag."
  type        = string
  default     = "tag-compliance"
}

variable "batch_size" {
  description = "SQS event source mapping batch size."
  type        = number
  default     = 10
}

variable "maximum_batching_window_seconds" {
  description = "SQS event source mapping maximum batching window."
  type        = number
  default     = 5
}

variable "max_receive_count" {
  description = "Deliveries before a message moves to the DLQ."
  type        = number
  default     = 3
}

variable "visibility_timeout_seconds" {
  description = "SQS visibility timeout. Must exceed the Lambda timeout plus batch processing time."
  type        = number
  default     = 300
}

variable "lambda_timeout_seconds" {
  description = "Lambda timeout."
  type        = number
  default     = 120
}

variable "alarm_actions" {
  description = "ARNs (e.g. SNS topics) notified by CloudWatch alarms."
  type        = list(string)
  default     = []
}

variable "tags" {
  description = "Tags applied to resources that support them."
  type        = map(string)
  default     = {}
}
