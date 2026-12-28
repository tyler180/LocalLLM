output "queue_url" {
  description = "URL of the work queue."
  value       = aws_sqs_queue.events.url
}

output "queue_arn" {
  value = aws_sqs_queue.events.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue for redrive."
  value       = aws_sqs_queue.dlq.url
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.tagger.function_name
}

output "lambda_role_arn" {
  description = "IAM role the pipeline Lambda runs as; member-account tagging roles must trust this ARN."
  value       = aws_iam_role.lambda.arn
}

output "event_rule_arn" {
  value = aws_cloudwatch_event_rule.tagging.arn
}

output "alarm_topic_arn" {
  value = aws_sns_topic.alarms.arn
}