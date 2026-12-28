output "queue_arn" {
  value = aws_sqs_queue.main.arn
}

output "queue_url" {
  value = aws_sqs_queue.main.url
}

output "dlq_arn" {
  value = aws_sqs_queue.dlq.arn
}

output "member_role_arn" {
  value = aws_iam_role.member.arn
}

output "rule_name" {
  value = aws_cloudwatch_event_rule.main.name
}

output "event_source_mapping_uuid" {
  value = aws_lambda_event_source_mapping.sqs.uuid
}