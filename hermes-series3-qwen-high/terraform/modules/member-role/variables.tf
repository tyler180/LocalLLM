variable "name" {
  description = "Base name for resources."
  type        = string
}

variable "trust_account_ids" {
  description = "Account IDs allowed to assume this role (the pipeline account)."
  type        = list(string)

  validation {
    condition     = length(var.trust_account_ids) > 0
    error_message = "At least one trusted account is required."
  }
}

variable "regions" {
  description = "Regions where tagging is permitted."
  type        = list(string)
  default     = ["us-east-1"]
}

variable "tags" {
  description = "Additional tags."
  type        = map(string)
  default     = {}
}