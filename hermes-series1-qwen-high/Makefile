# Tag Compliance Pipeline — build and check targets.
# Everything runs locally; no AWS credentials are read or required.

LAMBDA_DIR := lambda
DIST_DIR   := $(LAMBDA_DIR)/dist
ZIP_NAME   := tag-lambda.zip
GO         ?= go

.PHONY: all build test race vet fmt fmt-check tf-fmt tf-init tf-validate clean

all: fmt-check vet test build

## Go: compile the Lambda binary for Linux/arm64 and package it.
build:
	cd $(LAMBDA_DIR) && mkdir -p dist && \
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags="-s -w" \
	  -o dist/bootstrap ./cmd/tag-lambda && \
	cd dist && zip -q -9 $(ZIP_NAME) bootstrap && \
	echo "packaged $(DIST_DIR)/$(ZIP_NAME)"

## Go: offline unit tests.
test:
	cd $(LAMBDA_DIR) && $(GO) test ./...

## Go: race-enabled tests.
race:
	cd $(LAMBDA_DIR) && $(GO) test -race ./...

## Go: vet.
vet:
	cd $(LAMBDA_DIR) && $(GO) vet ./...

## Go: format.
fmt:
	cd $(LAMBDA_DIR) && $(GO) fmt ./...

fmt-check:
	@out=$$(cd $(LAMBDA_DIR) && gofmt -l .); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

## Terraform: format all files recursively.
tf-fmt:
	terraform fmt -recursive terraform

## Terraform: init without backend (module + example).
tf-init:
	cd terraform/examples/basic && terraform init -backend=false

## Terraform: validate example (requires tf-init first and a built zip).
tf-validate:
	cd terraform/examples/basic && terraform validate

clean:
	rm -f $(DIST_DIR)/$(ZIP_NAME) $(DIST_DIR)/bootstrap
	rm -rf terraform/examples/basic/.terraform terraform/examples/basic/.terraform.lock.hcl