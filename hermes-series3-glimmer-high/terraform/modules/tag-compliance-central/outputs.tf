output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "queue_url" {
  value = aws_sqs_queue.main.url
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "dlq_url" {
  value = aws_sqs_queue.dlq.url
}

output "lambda_function_name" {
  value = aws_lambda_function.tag_compliance.function_name
}

output "lambda_function_arn" {
  value = aws_lambda_function.tag_compliance.arn
}

output "lambda_role_arn" {
  value = aws_iam_role.lambda.arn
}
