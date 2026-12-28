output "queue_url" {
  description = "URL of the ingest queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue (inspect messages here after redrive)."
  value       = aws_sqs_queue.dlq.url
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "event_rule_arn" {
  description = "CloudTrail EventBridge rule filtering the three create events."
  value       = aws_cloudwatch_event_rule.cloudtrail.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.enforcer.function_name
}

output "lambda_role_arn" {
  description = "ARN of the Lambda execution role; target-account enforcement roles must trust this."
  value       = aws_iam_role.lambda.arn
}

output "log_group_name" {
  value = aws_cloudwatch_log_group.lambda.name
}