variable "project" {
  description = "Project name prefix for all resources."
  type        = string
}

variable "environment" {
  description = "Deployment environment label for this pipeline itself."
  type        = string
  default     = "security"
}

variable "tags" {
  description = "Common tags applied to all resources."
  type        = map(string)
  default     = {}
}

# --- Pipeline configuration (Lambda environment) ---------------------------

variable "dry_run" {
  description = "Audit-only mode: evaluate and log, never call tagging APIs. Defaults to true."
  type        = bool
  default     = true
}

variable "account_env_map" {
  description = "Map of AWS account ID to enforced environment value (dev/qa/prod)."
  type        = map(string)
  default     = {}
}

variable "allowed_role_arns" {
  description = "Assumed-role ARNs allowed to trigger tagging (cross-account allowlist)."
  type        = list(string)
  default     = []
}

variable "required_tags" {
  description = "Tag keys every resource must carry."
  type        = list(string)
  default     = ["environment", "managedby", "createdby"]
}

variable "managed_by_default" {
  description = "Value applied to managedby when absent. Empty string = report violation instead."
  type        = string
  default     = "unassigned"
}

variable "assume_role_name" {
  description = "Role name assumed inside foreign accounts to tag resources."
  type        = string
  default     = "TagEnforcementRole"
}

variable "max_concurrency" {
  description = "Parallel tag operations per batch (hard-capped at 5 in code)."
  type        = number
  default     = 5
}

variable "lambda_region" {
  description = "Region the Lambda runs in (also default tagging region)."
  type        = string
}

# --- Lambda packaging --------------------------------------------------------

variable "lambda_package_type" {
  description = "Either \"Image\" or \"Zip\"."
  type        = string
  default     = "Image"

  validation {
    condition     = contains(["Image", "Zip"], var.lambda_package_type)
    error_message = "lambda_package_type must be Image or Zip."
  }
}

variable "lambda_image_uri" {
  description = "ECR image URI (when lambda_package_type = Image)."
  type        = string
  default     = ""
}

variable "lambda_zip_path" {
  description = "Path to a deployment zip (when lambda_package_type = Zip)."
  type        = string
  default     = ""
}

variable "lambda_zip_s3_bucket" {
  description = "S3 bucket holding the zip (alternative to lambda_zip_path)."
  type        = string
  default     = ""
}

variable "lambda_zip_s3_key" {
  description = "S3 key of the zip."
  type        = string
  default     = ""
}

variable "lambda_memory_size" {
  type    = number
  default = 256
}

variable "lambda_timeout" {
  type    = number
  default = 60
}

variable "lambda_architecture" {
  type    = string
  default = "arm64"
}

variable "log_retention_days" {
  type    = number
  default = 90
}

# --- Queue -------------------------------------------------------------------

variable "queue_visibility_timeout" {
  description = "SQS visibility timeout in seconds; keep >= 6x lambda_timeout."
  type        = number
  default     = 360
}

variable "queue_max_receive_count" {
  description = "Deliveries before a message is redriven to the DLQ."
  type        = number
  default     = 5
}

variable "queue_retention_seconds" {
  type    = number
  default = 1209600 # 14 days
}

variable "batch_size" {
  description = "SQS batch size for the event source mapping."
  type        = number
  default     = 10
}

# --- Alarms ------------------------------------------------------------------

variable "alarm_sns_topic_arn" {
  description = "SNS topic subscribed by the on-call rotation. Alarms are created only if set."
  type        = string
  default     = ""
}

variable "alarm_email" {
  description = "If set and no SNS topic given, a simple email subscription is created (single-account convenience)."
  type        = string
  default     = ""
}