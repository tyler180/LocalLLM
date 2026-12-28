output "queue_url" {
  description = "Main SQS queue URL."
  value       = aws_sqs_queue.events.url
}

output "queue_arn" {
  value = aws_sqs_queue.events.arn
}

output "dead_letter_queue_url" {
  description = "DLQ URL. Replay from here after fixing the cause; do not delete DLQ messages before inspecting them."
  value       = aws_sqs_queue.dead_letter.url
}

output "dead_letter_queue_arn" {
  value = aws_sqs_queue.dead_letter.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.tagger.function_name
}

output "lambda_function_arn" {
  value = aws_lambda_function.tagger.arn
}

output "event_rule_name" {
  value = aws_cloudwatch_event_rule.tag_events.name
}
