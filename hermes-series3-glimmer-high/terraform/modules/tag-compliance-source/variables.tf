variable "name_prefix" {
  description = "Prefix for resources created in this source account."
  type        = string
  default     = "tag-compliance"
}

variable "central_account_id" {
  description = "AWS account ID that hosts the central SQS queue and Lambda."
  type        = string

  validation {
    condition     = can(regex("^\\d{12}$", var.central_account_id))
    error_message = "central_account_id must be a 12-digit AWS account ID."
  }
}

variable "queue_arn" {
  description = "ARN of the central SQS queue (output of the central module)."
  type        = string
}

variable "role_name" {
  description = "Name of the role the central Lambda assumes in this account."
  type        = string
  default     = "TagComplianceRole"
}

variable "external_id" {
  description = "Optional ExternalId required when the central account assumes this role. Empty disables the condition."
  type        = string
  default     = ""
}

variable "tags" {
  description = "Tags applied to supported resources."
  type        = map(string)
  default     = {}
}
