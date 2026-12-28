.PHONY: all build package test race vet fmt fmt-check tf-fmt tf-init tf-validate clean

GOFLAGS ?=
LDFLAGS := -s -w

all: fmt vet test build

## Build the Lambda binary for Linux arm64 (AL2023 runtime expects ./bootstrap).
build:
	mkdir -p build/tag-compliance
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(GOFLAGS) -ldflags '$(LDFLAGS)' \
		-o build/tag-compliance/bootstrap ./cmd/tag-compliance

## Alias used by the Terraform module (zip source dir).
package: build

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)

tf-fmt:
	terraform fmt -recursive

tf-init:
	cd terraform/modules/tag-compliance-pipeline && terraform init -backend=false
	cd examples/basic && terraform init -backend=false

tf-validate: tf-fmt
	cd terraform/modules/tag-compliance-pipeline && terraform validate
	cd examples/basic && terraform validate

clean:
	rm -rf build
