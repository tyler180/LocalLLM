.PHONY: build test vet fmt terraform-fmt terraform-validate

build:
	./scripts/build.sh

test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal
	terraform fmt -recursive terraform

terraform-validate:
	cd terraform/examples/complete && terraform init -backend=false && terraform validate
