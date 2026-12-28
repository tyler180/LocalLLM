output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "queue_url" {
  value = aws_sqs_queue.main.url
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "dlq_url" {
  value = aws_sqs_queue.dlq.url
}

output "event_rule_arn" {
  value = aws_cloudwatch_event_rule.api_calls.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.tagger.function_name
}

output "lambda_function_arn" {
  value = aws_lambda_function.tagger.arn
}

output "cross_account_role_arns" {
  description = "Allowlisted cross-account role ARNs derived from var.cross_account_roles (roles are created separately, in the source accounts)."
  value       = local.cross_account_role_arns
}
