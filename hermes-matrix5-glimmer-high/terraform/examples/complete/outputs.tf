output "queue_arn" {
  value = module.tag_compliance.queue_arn
}

output "dlq_arn" {
  value = module.tag_compliance.dlq_arn
}

output "lambda_arn" {
  value = module.tag_compliance.lambda_arn
}

output "event_rule_arn" {
  value = module.tag_compliance.event_rule_arn
}
