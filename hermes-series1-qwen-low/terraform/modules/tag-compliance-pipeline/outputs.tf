output "queue_url" {
  value       = aws_sqs_queue.main.url
  description = "URL of the main SQS queue."
}

output "queue_arn" {
  value       = aws_sqs_queue.main.arn
  description = "ARN of the main SQS queue."
}

output "dlq_arn" {
  value       = aws_sqs_queue.dlq.arn
  description = "ARN of the dead-letter queue."
}

output "dlq_url" {
  value       = aws_sqs_queue.dlq.url
  description = "URL of the dead-letter queue (for redrive tooling)."
}

output "lambda_function_name" {
  value       = aws_lambda_function.tag_compliance.function_name
  description = "Name of the tag compliance Lambda."
}

output "lambda_role_arn" {
  value       = aws_iam_role.lambda.arn
  description = "Execution role assumed by the Lambda."
}

output "event_rule_name" {
  value       = aws_cloudwatch_event_rule.cloudtrail.name
  description = "EventBridge rule forwarding CloudTrail events."
}
