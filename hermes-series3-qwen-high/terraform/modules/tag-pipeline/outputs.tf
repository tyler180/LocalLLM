output "queue_url" {
  description = "URL of the main SQS queue."
  value       = aws_sqs_queue.main.id
}

output "queue_arn" {
  description = "ARN of the main SQS queue."
  value       = aws_sqs_queue.main.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue."
  value       = aws_sqs_queue.dlq.id
}

output "dlq_arn" {
  description = "ARN of the dead-letter queue."
  value       = aws_sqs_queue.dlq.arn
}

output "lambda_function_name" {
  description = "Name of the tag compliance Lambda function."
  value       = aws_lambda_function.pipeline.function_name
}

output "lambda_role_arn" {
  description = "ARN of the Lambda execution role."
  value       = aws_iam_role.lambda.arn
}

output "event_rule_name" {
  description = "Name of the EventBridge rule capturing creation events."
  value       = aws_cloudwatch_event_rule.creation_events.name
}

output "alarm_topic_arn" {
  description = "SNS topic subscribed to pipeline alarms."
  value       = aws_sns_topic.alarms.arn
}