terraform {
  required_version = ">= 1.5"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

# Role assumed by the central Lambda to tag resources in this account.
# Granted only the tagging actions for the services the pipeline handles.
resource "aws_iam_role" "tagging" {
  name = var.role_name

  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Principal = {
        AWS = "arn:aws:iam::${var.central_account_id}:root"
      }
      Action = "sts:AssumeRole"
    }]
  })
  tags = var.tags
}

resource "aws_iam_role_policy" "tagging" {
  name = "tag-compliance-tagging"
  role = aws_iam_role.tagging.id

  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["ec2:CreateTags"]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["rds:AddTagsToResource"]
        Resource = "*"
      },
    ]
  })
}
