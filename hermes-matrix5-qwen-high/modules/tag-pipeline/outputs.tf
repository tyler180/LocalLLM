output "queue_url" {
  description = "URL of the main SQS queue."
  value       = aws_sqs_queue.main.url
}

output "queue_arn" {
  description = "ARN of the main SQS queue."
  value       = aws_sqs_queue.main.arn
}

output "dlq_url" {
  description = "URL of the dead-letter queue."
  value       = aws_sqs_queue.dead_letter.url
}

output "dlq_arn" {
  description = "ARN of the dead-letter queue."
  value       = aws_sqs_queue.dead_letter.arn
}

output "event_rule_arn" {
  description = "ARN of the EventBridge rule filtering CloudTrail management events."
  value       = aws_cloudwatch_event_rule.cloudtrail_api_calls.arn
}

output "lambda_function_name" {
  description = "Name of the tag compliance Lambda function."
  value       = aws_lambda_function.tag_compliance.function_name
}

output "lambda_role_arn" {
  description = "ARN of the Lambda execution role."
  value       = aws_iam_role.lambda.arn
}

output "hub_account_id" {
  description = "Account ID the pipeline is deployed into."
  value       = local.hub_account_id
}