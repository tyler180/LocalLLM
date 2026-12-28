output "queue_url" {
  description = "URL of the work queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  description = "ARN of the work queue."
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

output "lambda_function_name" {
  description = "Name of the tag compliance Lambda."
  value       = aws_lambda_function.pipeline.function_name
}

output "lambda_function_arn" {
  description = "ARN of the tag compliance Lambda."
  value       = aws_lambda_function.pipeline.arn
}

output "lambda_role_arn" {
  description = "IAM role assumed by the Lambda."
  value       = aws_iam_role.lambda.arn
}

output "event_rule_name" {
  description = "EventBridge rule routing creation events to the queue."
  value       = aws_cloudwatch_event_rule.creation_events.name
}

output "event_bus_arn" {
  description = "Event bus the pipeline consumes from."
  value       = local.event_bus_arn
}

output "event_source_mapping_uuid" {
  description = "UUID of the SQS event source mapping."
  value       = aws_lambda_event_source_mapping.sqs.uuid
}
