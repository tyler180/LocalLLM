terraform {
  required_version = ">= 1.5"
  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.0"
    }
  }
}

# Concrete example: hub 999988887777, dev 111111111111, qa 222222222222,
# prod 333333333333. Dry-run ON. Replace IDs/regions before any real use.
module "tag_compliance" {
  source = "../.."

  hub_account_id = "999988887777"

  account_environments = {
    "111111111111" = "dev"
    "222222222222" = "qa"
    "333333333333" = "prod"
  }

  account_roles = {
    "111111111111" = "arn:aws:iam::111111111111:role/TagCompliance"
    "222222222222" = "arn:aws:iam::222222222222:role/TagCompliance"
    "333333333333" = "arn:aws:iam::333333333333:role/TagCompliance"
  }

  dry_run         = true
  lambda_zip_path = "../../build/function.zip"
}
