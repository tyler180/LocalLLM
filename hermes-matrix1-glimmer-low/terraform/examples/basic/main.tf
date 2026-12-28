terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

provider "aws" {
  region = "us-east-1"
}

module "tag_pipeline" {
  source = "../../modules/tag-pipeline"

  name_prefix = "tag-pipeline"
  # Build first: scripts/build.sh produces build/tag-pipeline.zip
  lambda_zip_path = "${path.module}/../../../build/tag-pipeline.zip"

  source_account_ids = ["111111111111", "222222222222"]
  config_json = jsonencode({
    dryRun    = true
    managedBy = "tag-pipeline"
    accountEnv = {
      "111111111111" = "dev"
      "222222222222" = "prod"
    }
    allowedRoles = {
      "111111111111" = "TagPipelineRole"
      "222222222222" = "TagPipelineRole"
    }
    maxConcurrency = 5
    maxRetries     = 3
  })
  tags = {
    environment = "dev"
    managedby   = "tag-pipeline"
  }
}
