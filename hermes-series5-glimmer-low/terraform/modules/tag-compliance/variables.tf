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
  description = "Prefix for resource names"
  default     = "tag-compliance"
}

variable "lambda_zip_path" {
  type        = string
  description = "Path to the built Lambda deployment zip (see scripts/build.sh)"
}

variable "account_environments" {
  type        = map(string)
  description = "Source account ID -> required environment (dev/qa/prod)"
}

variable "roles" {
  type        = map(string)
  description = "Source account ID -> allowlisted cross-account role ARN the Lambda may assume"
  default     = {}
}

variable "managed_by" {
  type    = string
  default = "tag-compliance"
}

variable "dry_run" {
  type        = bool
  description = "Default true. Set false only after validating dry-run logs."
  default     = true
}

variable "max_receive_count" {
  type    = number
  default = 5
}

variable "batch_size" {
  type    = number
  default = 10
}

variable "alarm_email" {
  type    = string
  default = ""
}

variable "event_pattern" {
  type = object({
    sources     = list(string)
    event_names = list(string)
  })
  description = "EventBridge filter. Defaults cover RunInstances, CreateVolume, CreateDBInstance."
  default = {
    sources     = ["aws.ec2", "aws.rds"]
    event_names = ["RunInstances", "CreateVolume", "CreateDBInstance"]
  }
}
