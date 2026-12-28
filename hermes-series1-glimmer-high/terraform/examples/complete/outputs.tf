output "queue_arn" {
  value = module.tag_compliance.queue_arn
}

output "dlq_arn" {
  value = module.tag_compliance.dlq_arn
}

output "lambda_function_name" {
  value = module.tag_compliance.lambda_function_name
}

output "lambda_role_arn" {
  value = module.tag_compliance.lambda_role_arn
}

output "cross_account_role_arn" {
  value = aws_iam_role.tag_compliance.arn
}
