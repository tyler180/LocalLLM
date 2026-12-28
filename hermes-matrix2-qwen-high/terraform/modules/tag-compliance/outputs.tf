output "queue_url" {
  description = "URL of the main compliance queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  description = "ARN of the main compliance queue."
  value       = aws_sqs_queue.main.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue."
  value       = aws_sqs_queue.dlq.url
}

output "dlq_arn" {
  description = "ARN of the dead-letter queue."
  value       = aws_sqs_queue.dlq.arn
}

output "event_bus_name" {
  description = "Name of the central EventBridge bus; member accounts forward events here."
  value       = aws_cloudwatch_event_bus.this.name
}

output "event_bus_arn" {
  description = "ARN of the central EventBridge bus."
  value       = aws_cloudwatch_event_bus.this.arn
}

output "function_name" {
  description = "Name of the tagging Lambda."
  value       = aws_lambda_function.this.function_name
}

output "function_arn" {
  description = "ARN of the tagging Lambda."
  value       = aws_lambda_function.this.arn
}

output "alerts_topic_arn" {
  description = "SNS topic wired to the alarms."
  value       = aws_sns_topic.alerts.arn
}