.PHONY: build test fmt vet check tf-fmt tf-validate

# Build the Lambda zip for Terraform to package (provided.al2023, arm64).
build:
	sh scripts/build.sh

test:
	go test -race ./...

fmt:
	gofmt -w cmd internal
	terraform fmt -recursive terraform

vet:
	go vet ./...

# Offline checks only: no AWS calls, no deploy.
check: fmt vet test tf-validate

tf-validate:
	cd terraform/examples/central-account && terraform init -backend=false -input=false && terraform validate
