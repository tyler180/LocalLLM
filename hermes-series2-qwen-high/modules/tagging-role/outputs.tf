output "role_arn" {
  description = "ARN of the tagging role; feed this into the tag-pipeline module's account_roles map."
  value       = aws_iam_role.this.arn
}

output "role_name" {
  description = "Name of the tagging role."
  value       = aws_iam_role.this.name
}