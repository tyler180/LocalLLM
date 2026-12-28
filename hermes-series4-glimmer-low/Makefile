.PHONY: build test fmt vet tf-fmt tf-validate
build:
	sh scripts/build.sh
test:
	go test -race ./...
vet:
	go vet ./...
fmt:
	gofmt -w cmd internal
tf-fmt:
	terraform fmt -recursive terraform
tf-validate:
	cd terraform/examples/basic && terraform init -backend=false && terraform validate
