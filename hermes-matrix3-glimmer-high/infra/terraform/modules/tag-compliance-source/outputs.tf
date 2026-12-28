output "rule_arn" {
  value = aws_cloudwatch_event_rule.tag_compliance.arn
}

output "rule_name" {
  value = aws_cloudwatch_event_rule.tag_compliance.name
}
