variable "aws_region" {
  description = "AWS region for the central (Lambda) account."
  type        = string
  default     = "us-east-1"
}

variable "name_prefix" {
  description = "Prefix for created resource names."
  type        = string
  default     = "tag-compliance"
}

variable "lambda_zip_path" {
  description = "Path to the packaged Lambda zip. Run `make package` from the project root first."
  type        = string
  default     = "../../../build/tag-compliance.zip"
}

variable "dry_run" {
  description = "Start in dry-run mode (recommended). Set to false only after verifying log output."
  type        = bool
  default     = true
}

variable "managed_by" {
  description = "Value for the required managedby tag."
  type        = string
  default     = "tag-compliance"
}

variable "account_env_mappings" {
  description = "Map of AWS account ID to environment (dev, qa, prod). Include every account that may generate events."
  type        = map(string)
  default = {
    "111122223333" = "dev"
    "444455556666" = "qa"
    "777788889999" = "prod"
  }
}

variable "allowed_accounts" {
  description = "Accounts allowed for cross-account AssumeRole. Empty means all mapped accounts."
  type        = list(string)
  default     = []
}

variable "cross_account_role_name" {
  description = "Name of the role assumed in each target account."
  type        = string
  default     = "TagComplianceRole"
}

variable "max_concurrency" {
  description = "Maximum in-flight messages per batch (1-5)."
  type        = number
  default     = 5
}

variable "batch_size" {
  description = "SQS batch size for the event source mapping."
  type        = number
  default     = 10
}

variable "max_receive_count" {
  description = "Receive count before a message goes to the DLQ."
  type        = number
  default     = 3
}

variable "visibility_timeout_seconds" {
  description = "SQS visibility timeout (at least 6x the Lambda timeout of 60s)."
  type        = number
  default     = 360
}

variable "alarm_actions" {
  description = "Notification ARNs for alarms (e.g. an SNS topic)."
  type        = list(string)
  default     = []
}

variable "tags" {
  description = "Tags applied to taggable resources."
  type        = map(string)
  default     = {}
}
