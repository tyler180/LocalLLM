variable "central_account_id" {
  description = "AWS account ID hosting the central queue and Lambda."
  type        = string
}

variable "central_region" {
  description = "Region for the central stack (queue, Lambda, alarms)."
  type        = string
  default     = "us-west-2"
}

variable "source_accounts" {
  description = "Workload accounts to tag. Keys are arbitrary labels (dev, qa, prod); each entry maps an account ID to its environment and the region of that account's EventBridge bus."
  type = map(object({
    account_id  = string
    environment = string
    region      = string
  }))

  validation {
    condition     = alltrue([for a in values(var.source_accounts) : contains(["dev", "qa", "prod"], a.environment)])
    error_message = "source_accounts[*].environment must be dev, qa, or prod."
  }
}

variable "lambda_zip_path" {
  description = "Built Lambda artifact. Run scripts/build.sh from the repo root first; default is relative to this example directory."
  type        = string
  default     = "../../../build/lambda.zip"
}

variable "dry_run" {
  description = "Start in dry-run (true). Flip to false only after verifying dry-run logs."
  type        = bool
  default     = true
}
