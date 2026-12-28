variable "name" {
  description = "Role name to create in the member account."
  type        = string
  default     = "TagComplianceRole"
}

variable "trusted_account_ids" {
  description = "Account IDs (e.g. the pipeline home account) allowed to assume this role."
  type        = list(string)

  validation {
    condition     = length(var.trusted_account_ids) > 0
    error_message = "At least one trusted account id is required."
  }
}

variable "external_id" {
  description = "Optional sts:ExternalId required when assuming this role."
  type        = string
  default     = ""
}

variable "tags" {
  type    = map(string)
  default = {}
}
