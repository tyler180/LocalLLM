.PHONY: fmt vet test build terraform-fmt terraform-init terraform-validate

fmt:
	gofmt -w ./cmd ./internal

vet:
	go vet ./...

test:
	go test -race ./...

build:
	./scripts/build.sh arm64

terraform-fmt:
	terraform fmt -recursive infra/terraform

terraform-init:
	cd infra/terraform/examples/complete && terraform init -backend=false

terraform-validate:
	cd infra/terraform/examples/complete && terraform validate
