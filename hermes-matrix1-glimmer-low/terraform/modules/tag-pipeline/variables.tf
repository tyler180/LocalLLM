variable "name_prefix" {
  type    = string
  default = "tag-pipeline"
}
variable "lambda_zip_path" {
  type    = string
  default = ""
}
variable "create_lambda" {
  type    = bool
  default = true
}
variable "alarm_email" {
  type    = string
  default = ""
}
variable "visibility_timeout_seconds" {
  type    = number
  default = 300
}
variable "max_receive_count" {
  type    = number
  default = 5
}
variable "batch_size" {
  type    = number
  default = 10
}
variable "maximum_batching_window_in_seconds" {
  type    = number
  default = 5
}
variable "function_timeout" {
  type    = number
  default = 60
}
variable "config_json" {
  type    = string
  default = "{}"
}
variable "source_account_ids" {
  type    = list(string)
  default = []
}
variable "tags" {
  type    = map(string)
  default = {}
}
