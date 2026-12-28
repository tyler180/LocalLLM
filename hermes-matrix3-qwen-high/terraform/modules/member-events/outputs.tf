output "queue_arn" {
  description = "EventBridge target queue ARN (passed to the pipeline module's queue)."
  value       = var.pipeline_queue_arn
}

output "tagging_role_arn" {
  description = "ARN of the cross-account tagging role; add to the pipeline policy allowlist."
  value       = aws_iam_role.tagging.arn
}

output "event_rule_name" {
  description = "Name of the EventBridge rule forwarding create events."
  value       = aws_cloudwatch_event_rule.create_events.name
}
