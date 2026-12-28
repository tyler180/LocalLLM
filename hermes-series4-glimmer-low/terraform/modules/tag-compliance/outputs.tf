output "queue_url" { value = aws_sqs_queue.main.url }
output "dlq_url" { value = aws_sqs_queue.dlq.url }
output "lambda_name" { value = aws_lambda_function.tagger.function_name }
output "lambda_arn" { value = aws_lambda_function.tagger.arn }
