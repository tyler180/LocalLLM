output "central_queue_arn" {
  value = module.central.queue_arn
}

output "central_queue_url" {
  value = module.central.queue_url
}

output "central_dlq_arn" {
  value = module.central.dlq_arn
}

output "lambda_function_name" {
  value = module.central.lambda_function_name
}

output "source_role_arns" {
  value = {
    dev  = module.source_dev.role_arn
    qa   = module.source_qa.role_arn
    prod = module.source_prod.role_arn
  }
}
