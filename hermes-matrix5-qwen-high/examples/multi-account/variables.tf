variable "project" {
  description = "Project name used as a prefix for all resources."
  type        = string
  default     = "tag-pipeline"
}

variable "aws_region" {
  description = "Region for the pipeline and member roles."
  type        = string
  default     = "us-east-1"
}

variable "hub_account_id" {
  description = "12-digit account ID where the pipeline runs."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.hub_account_id))
    error_message = "hub_account_id must be a 12-digit AWS account ID."
  }
}

variable "member_dev_account_id" {
  description = "12-digit account ID of the dev member account."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.member_dev_account_id))
    error_message = "member_dev_account_id must be a 12-digit AWS account ID."
  }
}

variable "member_prod_account_id" {
  description = "12-digit account ID of the prod member account."
  type        = string

  validation {
    condition     = can(regex("^[0-9]{12}$", var.member_prod_account_id))
    error_message = "member_prod_account_id must be a 12-digit AWS account ID."
  }
}

variable "external_id" {
  description = "External ID for cross-account role assumption (empty disables the condition)."
  type        = string
  default     = ""
}

variable "managedby" {
  description = "Value for the required managedby tag."
  type        = string
  default     = "platform-team"
}

variable "dry_run" {
  description = "Keep true until you have watched the logs and trust the plan output."
  type        = bool
  default     = true
}

variable "lambda_zip_path" {
  description = "Path to the Lambda deployment zip produced by `make build-lambda`."
  type        = string
  default     = "../../build/tag-compliance-lambda.zip"
}

variable "tags" {
  description = "Tags applied to all resources."
  type        = map(string)
  default = {
    Owner     = "platform-team"
    CostCentr = "engineering"
  }
}