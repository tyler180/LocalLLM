variable "central_account_id" {
  description = "Account that owns the Lambda; the role trusts only this account."
  type        = string
}

variable "role_name" {
  description = "Name of the tagging role created in this (source) account."
  type        = string
  default     = "TagComplianceRole"
}

variable "tags" {
  type    = map(string)
  default = {}
}
