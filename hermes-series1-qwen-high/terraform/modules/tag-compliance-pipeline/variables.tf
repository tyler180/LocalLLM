variable "name_prefix" {
  description = "Prefix for all resource names."
  type        = string
  default     = "tag-compliance"
}

variable "lambda_zip_path" {
  description = "Path to the Lambda deployment package (zip) built by the Makefile."
  type        = string
}

variable "lambda_handler" {
  description = "Lambda handler name."
  type        = string
  default     = "bootstrap"
}

variable "lambda_runtime" {
  description = "Lambda runtime. Go binaries packaged as bootstrap use provided.al2023."
  type        = string
  default     = "provided.al2023"
}

variable "lambda_timeout" {
  description = "Lambda timeout in seconds. Must exceed the SQS batch processing budget."
  type        = number
  default     = 120
}

variable "lambda_memory" {
  description = "Lambda memory in MB."
  type        = number
  default     = 256
}

variable "lambda_architecture" {
  description = "Lambda instruction set architecture (arm64 or x86_64). Must match the build host or CI target."
  type        = string
  default     = "arm64"
}

variable "lambda_log_retention_days" {
  description = "CloudWatch log retention for the Lambda log group."
  type        = number
  default     = 30
}

variable "environment" {
  description = "Deployment environment label (dev/qa/prod)."
  type        = string
  default     = "dev"
}

variable "account_environments" {
  description = "Map of source AWS account ID to enforced environment value."
  type        = map(string)
  default = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }
}

variable "required_tags" {
  description = "Tag keys every governed resource must carry."
  type        = list(string)
  default     = ["managedby", "createdby"]
}

variable "default_role_name" {
  description = "Cross-account role name assumed in member accounts (must exist in each member account and trust the pipeline account)."
  type        = string
  default     = "tag-compliance-role"
}

variable "cross_account_role_arns" {
  description = "Optional explicit list of cross-account role ARNs the Lambda may assume (least privilege). When empty, the IAM policy allows sts:AssumeRole only on arn:aws:iam::*:role/<default_role_name>."
  type        = list(string)
  default     = []
}

variable "batch_size" {
  description = "SQS event source mapping batch size."
  type        = number
  default     = 10
}

variable "maximum_concurrency" {
  description = "Lambda reserved concurrency. The pipeline hard-caps in-flight work at 5 regardless."
  type        = number
  default     = 5
}

variable "function_response_types" {
  description = "ESM function response types. Must include ReportBatchItemFailures for partial batch failure reporting."
  type        = list(string)
  default     = ["ReportBatchItemFailures"]
}

variable "queue_visibility_timeout" {
  description = "SQS visibility timeout in seconds. Should be >= 6x the average batch processing time."
  type        = number
  default     = 300
}

variable "queue_max_receive_count" {
  description = "Number of receives before a message moves to the DLQ (redrive policy)."
  type        = number
  default     = 5
}

variable "queue_retention_seconds" {
  description = "SQS message retention period."
  type        = number
  default     = 1209600 # 14 days
}

variable "dlq_max_receive_count" {
  description = "Redrive attempts allowed before DLQ alarm fires (informational; DLQ has no further redrive)."
  type        = number
  default     = 3
}

variable "event_pattern" {
  description = "EventBridge event pattern. Defaults to CloudTrail management events for RunInstances, CreateVolume, CreateDBInstance."
  type        = any
  default = {
    source      = ["aws.ec2", "aws.rds"]
    detail-type = ["AWS API Call via CloudTrail"]
    detail = {
      eventName = ["RunInstances", "CreateVolume", "CreateDBInstance"]
    }
  }
}

variable "event_bus_name" {
  description = "EventBridge event bus name. Null uses the default bus."
  type        = string
  default     = null
}

variable "tags" {
  description = "Additional tags applied to all resources."
  type        = map(string)
  default     = {}
}

variable "alarm_email" {
  description = "Optional email address for an SNS topic that alarms publish to. Empty creates no topic."
  type        = string
  default     = ""
}

variable "create_kms_key" {
  description = "Create a customer-managed KMS key for the queues. False uses SQS-managed SSE."
  type        = bool
  default     = false
}