output "pipeline_queue_url" {
  description = "URL of the SQS queue fed by EventBridge."
  value       = aws_sqs_queue.pipeline.id
}

output "pipeline_queue_arn" {
  value = aws_sqs_queue.pipeline.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue."
  value       = aws_sqs_queue.dlq.id
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "lambda_function_name" {
  value = aws_lambda_function.this.function_name
}

output "lambda_role_arn" {
  description = "IAM role the Lambda assumes (grant this principal sts:AssumeRole on target-account tagger roles)."
  value       = aws_iam_role.lambda.arn
}

output "event_rule_arn" {
  value = aws_cloudwatch_event_rule.this.arn
}

output "tagger_role_arn" {
  description = "ARN of the in-account tagger role (only when create_tagger_role = true)."
  value       = var.create_tagger_role ? aws_iam_role.tagger[0].arn : null
}
