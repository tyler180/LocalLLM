variable "aws_region" {
  description = "Region for the central (hub) account stack."
  type        = string
  default     = "us-east-1"
}

variable "external_event_bus_account_ids" {
  description = "Member accounts allowed to forward CloudTrail events onto the central bus."
  type        = list(string)
  default     = ["111111111111", "222222222222", "333333333333"]
}

variable "alarm_email" {
  description = "Optional email for alarm notifications."
  type        = string
  default     = ""
}