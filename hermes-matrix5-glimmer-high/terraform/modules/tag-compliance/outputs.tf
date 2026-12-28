output "queue_arn" {
  description = "ARN of the main SQS queue."
  value       = aws_sqs_queue.main.arn
}

output "queue_url" {
  description = "URL of the main SQS queue."
  value       = aws_sqs_queue.main.url
}

output "dlq_arn" {
  description = "ARN of the dead-letter queue."
  value       = aws_sqs_queue.dlq.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue."
  value       = aws_sqs_queue.dlq.url
}

output "lambda_arn" {
  description = "ARN of the tag-compliance Lambda function."
  value       = aws_lambda_function.tag_compliance.arn
}

output "lambda_function_name" {
  description = "Name of the tag-compliance Lambda function."
  value       = aws_lambda_function.tag_compliance.function_name
}

output "lambda_role_arn" {
  description = "ARN of the Lambda execution role."
  value       = aws_iam_role.lambda.arn
}

output "event_rule_arn" {
  description = "ARN of the EventBridge rule feeding the queue."
  value       = aws_cloudwatch_event_rule.tag_events.arn
}

output "target_role_arn" {
  description = "ARN of the assumable target-account role, when create_target_role is true."
  value       = var.create_target_role ? aws_iam_role.target[0].arn : null
}
