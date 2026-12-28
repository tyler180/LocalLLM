output "queue_url" {
  description = "URL of the main processing queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue."
  value       = aws_sqs_queue.dlq.arn
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.tagger.function_name
}

output "lambda_role_arn" {
  description = "IAM role ARN of the pipeline Lambda."
  value       = aws_iam_role.lambda.arn
}

output "event_rule_arn" {
  value = aws_cloudwatch_event_rule.cloudtrail_events.arn
}