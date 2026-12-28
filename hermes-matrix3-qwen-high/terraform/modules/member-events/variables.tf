variable "name" {
  description = "Name prefix for resources in the member account."
  type        = string
}

variable "pipeline_queue_arn" {
  description = "ARN of the central pipeline SQS queue (in the pipeline account)."
  type        = string
}

variable "pipeline_account_id" {
  description = "Account ID of the pipeline account (for the tagging role trust policy)."
  type        = string
}

variable "tagging_role_name" {
  description = "Name of the role the pipeline assumes for cross-account tagging."
  type        = string
  default     = "TagComplianceRole"
}

variable "tags" {
  type    = map(string)
  default = {}
}
