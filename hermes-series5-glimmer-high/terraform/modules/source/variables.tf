variable "name_prefix" {
  type    = string
  default = "tag-compliance"
}

variable "central_account_id" {
  type        = string
  description = "Account that hosts the central SQS queue and Lambda."
}

variable "central_queue_arn" {
  type        = string
  description = "ARN of the central tag-compliance SQS queue (output of the central module)."
}

variable "central_lambda_role_arn" {
  type        = string
  description = "ARN of the central Lambda execution role; the only principal that may assume the source role."
}

variable "role_name" {
  type    = string
  default = "TagComplianceRole"
}

variable "event_names_ec2" {
  type    = list(string)
  default = ["RunInstances", "CreateVolume"]
}

variable "event_names_rds" {
  type    = list(string)
  default = ["CreateDBInstance"]
}
