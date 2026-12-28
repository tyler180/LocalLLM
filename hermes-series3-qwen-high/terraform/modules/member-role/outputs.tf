output "role_arn" {
  description = "ARN of the member-account tagging role."
  value       = aws_iam_role.tag_pipeline.arn
}

output "role_name" {
  description = "Name of the member-account tagging role."
  value       = aws_iam_role.tag_pipeline.name
}