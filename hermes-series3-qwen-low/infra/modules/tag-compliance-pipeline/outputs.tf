output "queue_url" {
  description = "URL of the main events queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue. Non-empty DLQ means messages exceeded maxReceiveCount; see README runbook."
  value       = aws_sqs_queue.dlq.url
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "event_rule_arn" {
  value = aws_cloudwatch_event_rule.cloudtrail_calls.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.processor.function_name
}

output "lambda_role_arn" {
  description = "Execution role ARN. Grant this role sts:AssumeRole in member accounts (with the external ID) to enable cross-account tagging."
  value       = aws_iam_role.lambda.arn
}

output "log_group_name" {
  value = aws_cloudwatch_log_group.lambda.name
}
