output "queue_url" {
  description = "URL of the main compliance SQS queue."
  value       = aws_sqs_queue.main.id
}

output "queue_arn" {
  description = "ARN of the main compliance SQS queue."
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

output "event_rule_arn" {
  description = "ARN of the EventBridge rule routing creation events."
  value       = aws_cloudwatch_event_rule.create_events.arn
}

output "lambda_function_name" {
  description = "Name of the Lambda function."
  value       = aws_lambda_function.tag_pipeline.function_name
}

output "lambda_role_arn" {
  description = "ARN of the Lambda execution role."
  value       = aws_iam_role.lambda.arn
}

output "event_source_mapping_uuid" {
  description = "UUID of the SQS event source mapping."
  value       = aws_lambda_event_source_mapping.sqs.uuid
}

output "alarm_topic_arn" {
  description = "ARN of the alarms SNS topic (empty string when alarm_email is unset)."
  value       = length(aws_sns_topic.alarms) > 0 ? aws_sns_topic.alarms[0].arn : ""
}