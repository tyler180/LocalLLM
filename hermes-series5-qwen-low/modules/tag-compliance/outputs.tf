output "queue_url" {
  description = "URL of the main work queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue."
  value       = aws_sqs_queue.dlq.url
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.main.function_name
}

output "lambda_role_arn" {
  value = aws_iam_role.lambda.arn
}

output "event_rule_arn" {
  value = aws_cloudwatch_event_rule.main.arn
}

output "event_pattern" {
  description = "The rendered EventBridge event pattern (for cross-account bus setup)."
  value       = local.event_pattern
}