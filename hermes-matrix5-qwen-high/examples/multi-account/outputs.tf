output "queue_url" {
  description = "Main SQS queue URL (EventBridge delivers CloudTrail events here)."
  value       = module.tag_pipeline.queue_url
}

output "dlq_url" {
  description = "Dead-letter queue URL; anything landing here needs redrive investigation."
  value       = module.tag_pipeline.dlq_url
}

output "lambda_function_name" {
  value = module.tag_pipeline.lambda_function_name
}

output "lambda_role_arn" {
  value = module.tag_pipeline.lambda_role_arn
}

output "member_dev_tag_role_arn" {
  value = module.member_dev_tag_role.role_arn
}

output "member_prod_tag_role_arn" {
  value = module.member_prod_tag_role.role_arn
}