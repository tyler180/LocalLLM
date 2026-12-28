.PHONY: build test vet fmt tf-fmt tf-validate check

build:
	./scripts/build.sh

test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w cmd internal

tf-fmt:
	terraform fmt -recursive terraform

tf-validate:
	terraform -chdir=terraform/examples/basic init -backend=false
	terraform -chdir=terraform/examples/basic validate

check: fmt test vet tf-fmt tf-validate
	@echo "all local checks passed"
