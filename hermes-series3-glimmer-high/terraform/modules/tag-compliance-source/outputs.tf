output "role_arn" {
  value = aws_iam_role.tag_compliance.arn
}

output "role_name" {
  value = aws_iam_role.tag_compliance.name
}

output "event_rule_arn" {
  value = aws_cloudwatch_event_rule.api_events.arn
}

output "event_rule_name" {
  value = aws_cloudwatch_event_rule.api_events.name
}
