.PHONY: all build test vet fmt tf-fmt tf-validate clean

all: fmt vet test build

## Build the Lambda zip (build/tag-compliance-lambda.zip)
build:
	./scripts/build.sh

## Run unit tests with the race detector
test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed"; exit 1)

tf-fmt:
	terraform fmt -recursive infra

tf-init:
	cd infra/examples/basic && terraform init -backend=false

tf-validate: tf-fmt tf-init
	cd infra/examples/basic && terraform validate

clean:
	rm -rf build infra/examples/basic/.terraform*
