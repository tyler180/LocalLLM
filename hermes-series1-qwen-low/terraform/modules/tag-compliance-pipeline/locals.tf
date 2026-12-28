data "aws_caller_identity" "current" {}

locals {
  name = var.name
  common_tags = merge(
    var.tags,
    {
      ManagedBy = "terraform"
      Module    = "tag-compliance-pipeline"
    },
  )
}
