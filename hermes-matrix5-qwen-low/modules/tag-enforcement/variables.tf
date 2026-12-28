variable "name" {
  description = "Name prefix for all resources"
  type        = string
}

variable "event_patterns" {
  description = "EventBridge event patterns (JSON) selecting which CloudTrail API calls are captured"
  type        = string
  default     = "[{\"source\":[\"aws.ec2\"],\"detail-type\":[\"AWS API Call via CloudTrail\"],\"detail\":{\"eventName\":[\"RunInstances\",\"CreateVolume\"],\"eventSource\":[\"ec2.amazonaws.com\"]}},{\"source\":[\"aws.rds\"],\"detail-type\":[\"AWS API Call via CloudTrail\"],\"detail\":{\"eventName\":[\"CreateDBInstance\"],\"eventSource\":[\"rds.amazonaws.com\"]}}]"
}

variable "lambda_function_arn" {
  description = "ARN of the tag-enforcer Lambda function"
  type        = string
}

variable "max_receive_count" {
  description = "Deliveries before a message is moved to the DLQ"
  type        = number
  default     = 4
}

variable "visibility_timeout_seconds" {
  description = "SQS visibility timeout; must exceed the Lambda timeout"
  type        = number
  default     = 300
}

variable "tags" {
  type    = map(string)
  default = {}
}

variable "assume_role_name" {
  description = "Name of the cross-account role assumed in member accounts"
  type        = string
  default     = "TagEnforcementRole"
}

variable "pipeline_account_id" {
  description = "Account ID running the tag-enforcement pipeline"
  type        = string
}

variable "alarm_email" {
  description = "Email subscribed to alarm notifications; empty disables SNS alarm topic"
  type        = string
  default     = ""
}

variable "alarm_sns_topic_arn" {
  description = "Existing SNS topic for alarms; takes precedence over alarm_email"
  type        = string
  default     = ""
}

variable "lambda_function_name" {
  description = "Name of the Lambda function (for alarm dimensions)"
  type        = string
}