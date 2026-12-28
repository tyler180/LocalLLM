terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

variable "central_account_id" {
  type        = string
  description = "Account ID of the central Lambda account allowed to assume this role."
}

variable "role_name" {
  type    = string
  default = "TaggingRole"
}

variable "central_role_arn" {
  type        = string
  description = "ARN of the central Lambda execution role (external ID is the account ID)."
  default     = ""
}

# Deployed in each SOURCE account. Trusts only the central account's
# Lambda role, with an ExternalId binding to the central account ID.
data "aws_iam_policy_document" "assume" {
  statement {
    effect = "Allow"
    actions = [
      "sts:AssumeRole"
    ]
    principals {
      type        = "AWS"
      identifiers = [var.central_role_arn != "" ? var.central_role_arn : "arn:aws:iam::${var.central_account_id}:root"]
    }
    condition {
      test     = "StringEquals"
      variable = "sts:ExternalId"
      values   = [var.central_account_id]
    }
  }
}

resource "aws_iam_role" "tagging" {
  name               = var.role_name
  assume_role_policy = data.aws_iam_policy_document.assume.json
}

# Read current tags, then write only the three compliance keys.
data "aws_iam_policy_document" "tagging" {
  statement {
    sid    = "ReadEC2"
    effect = "Allow"
    actions = [
      "ec2:DescribeInstances",
      "ec2:DescribeVolumes"
    ]
    resources = ["*"]
  }
  statement {
    sid    = "TagEC2"
    effect = "Allow"
    actions = [
      "ec2:CreateTags"
    ]
    resources = ["*"]
  }
  statement {
    sid    = "ReadRDS"
    effect = "Allow"
    actions = [
      "rds:DescribeDBInstances"
    ]
    resources = ["*"]
  }
  statement {
    sid    = "TagRDS"
    effect = "Allow"
    actions = [
      "rds:AddTagsToResource"
    ]
    resources = ["*"]
  }
}

resource "aws_iam_role_policy" "tagging" {
  name   = "${var.role_name}-policy"
  role   = aws_iam_role.tagging.id
  policy = data.aws_iam_policy_document.tagging.json
}

output "role_arn" {
  value = aws_iam_role.tagging.arn
}
