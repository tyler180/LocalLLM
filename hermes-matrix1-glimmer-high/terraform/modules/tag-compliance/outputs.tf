output "lambda_function_name" {
  value = aws_lambda_function.tagging.function_name
}

output "lambda_arn" {
  value = aws_lambda_function.tagging.arn
}

output "lambda_role_arn" {
  value = aws_iam_role.lambda.arn
}

output "queue_url" {
  value = aws_sqs_queue.main.url
}

output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "dlq_url" {
  value = aws_sqs_queue.dlq.url
}

output "event_rule_arn" {
  value = aws_cloudwatch_event_rule.tagging.arn
}

output "event_source_mapping_uuid" {
  value = aws_lambda_event_source_mapping.sqs.uuid
}
