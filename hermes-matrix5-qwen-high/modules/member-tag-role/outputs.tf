output "role_arn" {
  description = "ARN of the member-account tagging role; add this to the hub pipeline's member_roles allowlist."
  value       = aws_iam_role.tag_writer.arn
}

output "role_name" {
  description = "Name of the member-account tagging role."
  value       = aws_iam_role.tag_writer.name
}

output "member_account_id" {
  description = "Account ID this role was deployed into."
  value       = data.aws_caller_identity.current.account_id
}