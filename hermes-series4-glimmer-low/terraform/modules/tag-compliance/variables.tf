variable "name" {
  type = string
}
variable "lambda_zip_path" {
  type = string
}
variable "account_environments" {
  type = map(string)
  # e.g. { "111111111111" = "dev", "222222222222" = "prod" }
}
variable "allowed_roles" {
  type = map(string)
  # account ID -> role ARN the Lambda may AssumeRole into
}
variable "managed_by" {
  type    = string
  default = "tag-compliance"
}
variable "dry_run" {
  type    = bool
  default = true
}
variable "lambda_timeout" {
  type    = number
  default = 60
}
variable "batch_size" {
  type    = number
  default = 10
}
variable "max_receive_count" {
  type    = number
  default = 5
}
variable "alarm_email" {
  type    = string
  default = ""
}
variable "source_accounts" {
  type        = list(string)
  default     = []
  description = "Optional allowlist of source account IDs (enforced in code via account_environments/allowed_roles)."
}
