variable "name_prefix" {
  description = "Prefix for resources created in the source account."
  type        = string
  default     = "tag-compliance"
}

variable "source_account_id" {
  description = "Account ID of the workload account this rule runs in."
  type        = string
}

variable "target_queue_arn" {
  description = "ARN of the central-account SQS queue to deliver events to."
  type        = string
}

variable "event_names" {
  description = "CloudTrail event names to forward."
  type        = list(string)
  default     = ["RunInstances", "CreateVolume", "CreateDBInstance"]
}
