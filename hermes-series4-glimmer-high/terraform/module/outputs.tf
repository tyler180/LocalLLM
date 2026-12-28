output "queue_url" {
  description = "Main SQS queue URL."
  value       = aws_sqs_queue.main.id
}

output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "dlq_url" {
  description = "Dead-letter queue URL (redrive target for poison messages)."
  value       = aws_sqs_queue.dlq.id
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.tagger.function_name
}

output "lambda_function_arn" {
  value = aws_lambda_function.tagger.arn
}

output "lambda_role_arn" {
  description = "Handler Lambda execution role. Target-account cross-account roles must trust this principal."
  value       = aws_iam_role.lambda.arn
}

output "event_rule_ec2_arn" {
  value = aws_cloudwatch_event_rule.tag_events_ec2.arn
}

output "event_rule_rds_arn" {
  value = aws_cloudwatch_event_rule.tag_events_rds.arn
}
