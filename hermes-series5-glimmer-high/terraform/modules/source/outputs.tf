output "ec2_rule_arn" {
  value = aws_cloudwatch_event_rule.ec2.arn
}

output "rds_rule_arn" {
  value = aws_cloudwatch_event_rule.rds.arn
}

output "event_rule_arns" {
  value = [aws_cloudwatch_event_rule.ec2.arn, aws_cloudwatch_event_rule.rds.arn]
}

output "role_arn" {
  value = aws_iam_role.tag_compliance.arn
}

output "role_name" {
  value = aws_iam_role.tag_compliance.name
}
