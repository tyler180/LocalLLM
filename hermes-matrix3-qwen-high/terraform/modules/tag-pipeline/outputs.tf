output "queue_url" {
  description = "URL of the central work queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  description = "ARN of the central work queue; member accounts target this."
  value       = aws_sqs_queue.main.arn
}

output "dead_letter_queue_arn" {
  description = "ARN of the DLQ; redrive from here after fixing root causes."
  value       = aws_sqs_queue.dead_letter.arn
}

output "lambda_function_name" {
  description = "Name of the tag compliance Lambda."
  value       = aws_lambda_function.tagger.function_name
}

output "lambda_role_arn" {
  description = "IAM role ARN assumed by the Lambda."
  value       = aws_iam_role.lambda.arn
}

output "dlq_alarm_arn" {
  description = "Alarm that fires when messages reach the DLQ."
  value       = aws_cloudwatch_metric_alarm.dlq_not_empty.arn
}
