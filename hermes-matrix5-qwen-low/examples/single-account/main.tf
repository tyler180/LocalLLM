# Concrete single-region example. Deploys into the "pipeline" account:
# - packages the Go Lambda from source (run `make package` first)
# - creates the Lambda execution role (least privilege)
# - creates the tag-enforcement module stack (queue, DLQ, rule, ESM, alarms)
#
# Member accounts: deploy an equivalent TagEnforcementRole trusting this
# account (modules/tag-enforcement/iam.tf is the template).

terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
    archive = {
      source  = "hashicorp/archive"
      version = ">= 2.4"
    }
  }
}

provider "aws" {
  region = var.region
  # Credentials come from the standard chain (profile/env). Never committed.
}

variable "region" {
  type    = string
  default = "us-east-1"
}

variable "pipeline_account_id" {
  description = "Account ID running the pipeline (defaults to the deployed account)"
  type        = string
  default     = ""
}

data "aws_caller_identity" "current" {}

locals {
  account_id = var.pipeline_account_id != "" ? var.pipeline_account_id : data.aws_caller_identity.current.account_id
}

# ---------------------------------------------------------------------------
# Lambda packaging: uses the zip produced by `make package`.
# ---------------------------------------------------------------------------

data "archive_file" "lambda" {
  type        = "zip"
  source_file = "${path.root}/../../bin/tag-enforcer-bootstrap"
  output_path = "${path.root}/../../bin/tag-enforcer.zip"
}

# ---------------------------------------------------------------------------
# Least-privilege Lambda execution role.
# ---------------------------------------------------------------------------

data "aws_iam_policy_document" "lambda_assume" {
  statement {
    actions = ["sts:AssumeRole"]
    principals {
      type        = "Service"
      identifiers = ["lambda.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "lambda" {
  name               = "tag-enforcer-lambda-role"
  assume_role_policy = data.aws_iam_policy_document.lambda_assume.json
}

data "aws_iam_policy_document" "lambda" {
  statement {
    sid = "ConsumeQueue"
    actions = [
      "sqs:ReceiveMessage",
      "sqs:ChangeMessageVisibility",
      "sqs:GetQueueAttributes",
      "sqs:GetQueueUrl",
      "sqs:DeleteMessage",
    ]
    resources = ["arn:aws:sqs:*:${local.account_id}:tag-enforcement-queue"]
  }

  statement {
    sid       = "Logs"
    actions   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
    resources = ["arn:aws:logs:*:${local.account_id}:*"]
  }

  statement {
    sid = "TagEC2"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes",
      "ec2:CreateTags",
    ]
    resources = ["*"] # tag/describe APIs do not support resource-level scoping
  }

  statement {
    sid = "TagRDS"
    actions = [
      "rds:ListTagsForResource",
      "rds:AddTagsToResource",
      "rds:DescribeDBInstances",
    ]
    resources = ["*"]
  }

  statement {
    sid       = "AssumeMemberRoles"
    actions   = ["sts:AssumeRole"]
    resources = ["arn:aws:iam::*:role/TagEnforcementRole"]
  }
}

resource "aws_iam_role_policy" "lambda" {
  name   = "tag-enforcer-lambda-policy"
  role   = aws_iam_role.lambda.id
  policy = data.aws_iam_policy_document.lambda.json
}

resource "aws_lambda_function" "tag_enforcer" {
  function_name    = "tag-enforcer"
  role             = aws_iam_role.lambda.arn
  runtime          = "provided.al2023"
  handler          = "not-used" # custom runtime
  filename         = data.archive_file.lambda.output_path
  source_code_hash = data.archive_file.lambda.output_base64sha256
  timeout          = 120
  memory_size      = 256

  environment {
    variables = {
      TAGPIPE_DRY_RUN = "true"
      TAGPIPE_ACCOUNT_ENV_JSON = jsonencode({
        (local.account_id) = "dev"
        # example member accounts:
        # "222222222222" = "qa"
        # "333333333333" = "prod"
      })
      TAGPIPE_OWN_ACCOUNT        = local.account_id
      TAGPIPE_ASSUME_ROLE_NAME   = "TagEnforcementRole"
      TAGPIPE_ALLOWED_ROLES      = "TagEnforcementRole"
      TAGPIPE_MANAGED_BY_DEFAULT = "platform-tagging"
      TAGPIPE_MAX_CONCURRENCY    = "5"
      TAGPIPE_DEDUPE_TTL_SECONDS = "900"
      TAGPIPE_SESSION_NAME       = "tag-enforcer-session"
    }
  }

  tags = { Project = "tag-enforcement" }
}

module "tag_enforcement" {
  source = "../../modules/tag-enforcement"

  name                 = "tag-enforcement"
  lambda_function_arn  = aws_lambda_function.tag_enforcer.arn
  lambda_function_name = aws_lambda_function.tag_enforcer.function_name
  pipeline_account_id  = local.account_id
  assume_role_name     = "TagEnforcementRole"

  tags = {
    Project   = "tag-enforcement"
    ManagedBy = "terraform"
  }
}

output "queue_url" {
  value = module.tag_enforcement.queue_url
}

output "dlq_arn" {
  value = module.tag_enforcement.dlq_arn
}

output "member_role_arn" {
  description = "Replicate this role in each member account, trusting the pipeline account"
  value       = module.tag_enforcement.member_role_arn
}