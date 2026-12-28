# Deploy this file (or equivalent) in EACH source account.
# It creates TagPipelineRole trusting the central account that runs the Lambda.
# It is intentionally separate: a single Terraform run cannot create IAM roles
# in another account without an assumable deployment role there.
variable "central_account_id" {
  type = string
}
variable "cross_account_role_name" {
  type    = string
  default = "TagPipelineRole"
}

resource "aws_iam_role" "cross_account" {
  name = var.cross_account_role_name
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Principal = {
        AWS = "arn:aws:iam::${var.central_account_id}:root"
      }
      Action = "sts:AssumeRole"
      Condition = {
        StringEquals = { "sts:ExternalId" = "tag-pipeline" }
      }
    }]
  })
}

resource "aws_iam_role_policy" "cross_account" {
  name = "tag-pipeline"
  role = aws_iam_role.cross_account.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Effect   = "Allow"
        Action   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
        Resource = "*"
      },
      {
        Effect   = "Allow"
        Action   = ["rds:DescribeDBInstances", "rds:AddTagsToResource"]
        Resource = "*"
      }
    ]
  })
}
