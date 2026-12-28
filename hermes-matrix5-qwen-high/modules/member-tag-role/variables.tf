variable "project" {
  description = "Project name, used as a resource name prefix."
  type        = string
}

variable "environment" {
  description = "Deployment environment of the member account (dev/qa/prod)."
  type        = string
  validation {
    condition     = contains(["dev", "qa", "prod"], var.environment)
    error_message = "environment must be dev, qa or prod."
  }
}

variable "hub_account_id" {
  description = "Account ID allowed to assume the tagging role (the pipeline hub)."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.hub_account_id))
    error_message = "hub_account_id must be a 12-digit AWS account ID."
  }
}

variable "external_id" {
  description = "Optional sts:ExternalId required when assuming the role. Strongly recommended for cross-account trust."
  type        = string
  default     = ""
}

variable "max_session_duration" {
  description = "Max session duration for assumed-role sessions (seconds)."
  type        = number
  default     = 3600
}

variable "tags" {
  description = "Tags applied to all resources."
  type        = map(string)
  default     = {}
}