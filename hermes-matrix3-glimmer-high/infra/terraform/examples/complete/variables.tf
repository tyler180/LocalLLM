variable "central_account_id" {
  description = "Central (management) account ID."
  type        = string
}

variable "dev_account_id" {
  type = string
}

variable "qa_account_id" {
  type = string
}

variable "prod_account_id" {
  type = string
}

variable "central_region" {
  type    = string
  default = "us-east-1"
}

variable "dev_region" {
  type    = string
  default = "us-east-1"
}

variable "qa_region" {
  type    = string
  default = "us-west-2"
}

variable "prod_region" {
  type    = string
  default = "eu-west-1"
}

variable "dry_run" {
  description = "Start in dry-run mode. Set to false only after verifying logs in a non-production account."
  type        = bool
  default     = true
}

variable "lambda_zip_path" {
  description = "Packaged Lambda zip, produced by scripts/build.sh."
  type        = string
  default     = "../../../../dist/tag-compliance.zip"
}

variable "alarm_actions" {
  type    = list(string)
  default = []
}
