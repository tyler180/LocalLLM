# Least privilege: the Lambda may only assume the allowlisted roles, read
# from / write tags on the three resource types, and manage its own queue.
resource "aws_iam_role" "lambda" {
  name = "${var.name_prefix}-lambda-role"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Principal = {
        Service = "lambda.amazonaws.com"
      }
      Action = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "lambda" {
  name = "${var.name_prefix}-lambda-policy"
  role = aws_iam_role.lambda.id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "AssumeAllowlistedRoles"
        Effect   = "Allow"
        Action   = "sts:AssumeRole"
        Resource = [for arn in values(var.account_roles) : arn]
      },
      {
        Sid      = "ReadAndTagEC2"
        Effect   = "Allow"
        Action   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
        Resource = "*"
      },
      {
        Sid      = "ReadAndTagRDS"
        Effect   = "Allow"
        Action   = ["rds:DescribeDBInstances", "rds:AddTagsToResource"]
        Resource = "*"
      },
      {
        Sid      = "OwnQueue"
        Effect   = "Allow"
        Action   = ["sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:ChangeMessageVisibility"]
        Resource = aws_sqs_queue.main.arn
      },
      {
        Sid      = "Logs"
        Effect   = "Allow"
        Action   = ["logs:CreateLogGroup", "logs:CreateLogStream", "logs:PutLogEvents"]
        Resource = "arn:aws:logs:*:${var.hub_account_id}:log-group:/aws/lambda/${var.name_prefix}-lambda:*"
      }
    ]
  })
}

# The assumed cross-account role: it may only read and tag, and only when
# assumed by the hub Lambda role.
resource "aws_iam_role" "target" {
  for_each = var.account_roles
  name     = "TagCompliance"
  assume_role_policy = jsonencode({
    Version = "2012-10-17"
    Statement = [{
      Effect = "Allow"
      Principal = {
        AWS = "arn:aws:iam::${var.hub_account_id}:root"
      }
      Action = "sts:AssumeRole"
    }]
  })
}

resource "aws_iam_role_policy" "target" {
  for_each = var.account_roles
  name     = "tag-compliance"
  role     = aws_iam_role.target[each.key].id
  policy = jsonencode({
    Version = "2012-10-17"
    Statement = [
      {
        Sid      = "ReadAndTagEC2"
        Effect   = "Allow"
        Action   = ["ec2:DescribeInstances", "ec2:DescribeVolumes", "ec2:CreateTags"]
        Resource = "*"
      },
      {
        Sid      = "ReadAndTagRDS"
        Effect   = "Allow"
        Action   = ["rds:DescribeDBInstances", "rds:AddTagsToResource"]
        Resource = "*"
      }
    ]
  })
}
