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
  description = "Prefix for all resources, e.g. tag-pipeline"
}

variable "lambda_zip_path" {
  type        = string
  description = "Path to the built Lambda zip (bootstrap binary named bootstrap)."
}

variable "account_environments" {
  type        = map(string)
  description = "Source account ID -> environment (dev|qa|prod)."
}

variable "allowed_roles" {
  type        = list(string)
  description = "Role names the Lambda may assume in source accounts."
  default     = ["TaggingRole"]
}

variable "role_name" {
  type        = string
  description = "Name of the cross-account tagging role."
  default     = "TaggingRole"
}

variable "managedby" {
  type    = string
  default = "tag-pipeline"
}

variable "dry_run" {
  type    = bool
  default = true
}

variable "event_pattern" {
  type        = string
  description = "EventBridge pattern filtering CloudTrail API events for RunInstances, CreateVolume, CreateDBInstance. Null uses the built-in default."
  default     = null
}

variable "alarm_email" {
  type    = string
  default = ""
}

data "aws_caller_identity" "current" {}

data "aws_region" "current" {}

locals {
  default_event_pattern = jsonencode({
    source      = ["aws.ec2", "aws.rds"]
    detail_type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = {
        anything = ["RunInstances", "CreateVolume", "CreateDBInstance"]
      }
    }
  })
  effective_event_pattern = var.event_pattern != null ? var.event_pattern : local.default_event_pattern
  config_json = jsonencode({
    account_environments = var.account_environments
    allowed_roles        = var.allowed_roles
    role_name            = var.role_name
    managedby            = var.managedby
    dry_run              = var.dry_run
    concurrency          = 5
  })
}
