variable "name" {
  description = "Name of the tagging role."
  type        = string
  default     = "TagCompliancePipelineTagger"
}

variable "trust_account_ids" {
  description = "AWS account IDs allowed to assume this role (the pipeline/audit account)."
  type        = list(string)

  validation {
    condition     = length(var.trust_account_ids) > 0
    error_message = "At least one trusted account is required."
  }
}

variable "external_id" {
  description = "Optional external id required when assuming the role (confused-deputy protection)."
  type        = string
  default     = null
}

variable "trusted_regions" {
  description = "Regions the role may be assumed from (restricts cross-region confused deputy)."
  type        = list(string)
  default     = null
}

variable "tags" {
  description = "Tags applied to the role."
  type        = map(string)
  default     = {}
}