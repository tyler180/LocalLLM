output "queue_url" {
  description = "URL of the main work queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  description = "ARN of the main work queue."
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
  description = "Name of the Lambda function."
  value       = aws_lambda_function.tag_compliance.function_name
}

output "lambda_role_arn" {
  description = "ARN of the Lambda execution role (grant this in target accounts to allow cross-account tagging)."
  value       = aws_iam_role.lambda.arn
}

output "event_rule_name" {
  description = "Name of the EventBridge rule."
  value       = aws_cloudwatch_event_rule.create_events.name
}

output "alarm_names" {
  description = "Names of the CloudWatch alarms created by the module."
  value = [
    aws_cloudwatch_metric_alarm.dlq_not_empty.alarm_name,
    aws_cloudwatch_metric_alarm.queue_age.alarm_name,
    aws_cloudwatch_metric_alarm.lambda_errors.alarm_name,
    aws_cloudwatch_metric_alarm.lambda_throttles.alarm_name,
  ]
}