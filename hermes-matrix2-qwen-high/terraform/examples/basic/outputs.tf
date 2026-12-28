output "queue_url" {
  value = module.tag_compliance.queue_url
}

output "dlq_url" {
  value = module.tag_compliance.dlq_url
}

output "event_bus_arn" {
  value = module.tag_compliance.event_bus_arn
}

output "function_name" {
  value = module.tag_compliance.function_name
}