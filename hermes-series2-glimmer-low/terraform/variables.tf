terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

variable "name_prefix" {
  type        = string
  description = "Prefix for all resources."
  default     = "tag-compliance"
}

variable "hub_account_id" {
  type        = string
  description = "Account hosting the Lambda (the hub)."
}

variable "account_environments" {
  type        = map(string)
  description = "Account ID -> environment (dev|qa|prod)."
}

variable "account_roles" {
  type        = map(string)
  description = "Account ID -> allowlisted cross-account role ARN the Lambda may assume."
}

variable "managed_by" {
  type    = string
  default = "tag-compliance"
}

variable "dry_run" {
  type    = bool
  default = true
}

variable "lambda_zip_path" {
  type        = string
  description = "Path to the built Lambda zip (see scripts/build.sh)."
  default     = "../build/function.zip"
}

variable "alarm_email" {
  type    = string
  default = ""
}

variable "max_receive_count" {
  type    = number
  default = 3
}

variable "batch_size" {
  type    = number
  default = 10
}

variable "function_timeout" {
  type    = number
  default = 60
}
