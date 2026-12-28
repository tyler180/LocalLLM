.DEFAULT_GOAL := all

PROJECT      := tag-compliance-lambda
BUILD_DIR    := build
BINARY       := $(BUILD_DIR)/bootstrap
ZIP          := $(BUILD_DIR)/tag-compliance-lambda.zip
GO           ?= go
TERRAFORM    ?= terraform
LAMBDA_ARCH  ?= arm64

.PHONY: all build test vet fmt fmt-check lint clean validate

all: fmt-check vet test build

## build: compile the Lambda for Linux and package the deployment zip
build: $(ZIP)

$(ZIP): $(BINARY)
	cd $(BUILD_DIR) && zip -q $(notdir $(ZIP)) bootstrap

GO_SOURCES := $(shell find cmd internal -name '*.go' 2>/dev/null)

$(BINARY): $(GO_SOURCES)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(LAMBDA_ARCH) $(GO) build -trimpath -ldflags='-s -w' -o $(BINARY) ./cmd/tag-compliance-lambda

## test: run unit tests (offline; no AWS calls)
test:
	$(GO) test -race -count=1 ./...

## vet: static analysis
vet:
	$(GO) vet ./...

## fmt: format Go and Terraform code
fmt:
	gofmt -w ./cmd ./internal
	$(TERRAFORM) fmt -recursive terraform

## fmt-check: fail if anything is unformatted
fmt-check:
	@out=$$(gofmt -l ./cmd ./internal); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	$(TERRAFORM) fmt -check -recursive terraform

## lint: fmt-check + vet + test
lint: fmt-check vet test

## validate: terraform fmt/init/validate for module and example (no AWS access)
validate:
	$(TERRAFORM) fmt -check -recursive terraform
	cd terraform/modules/tag-compliance-pipeline && \
		$(TERRAFORM) init -backend=false -input=false && \
		$(TERRAFORM) validate
	cd terraform/modules/tag-compliance-target-role && \
		$(TERRAFORM) init -backend=false -input=false && \
		$(TERRAFORM) validate
	cd terraform/examples/default && \
		$(TERRAFORM) init -backend=false -input=false && \
		$(TERRAFORM) validate

## clean: remove build artifacts and terraform caches
clean:
	rm -rf $(BUILD_DIR)
	find terraform -type d -name '.terraform' -exec rm -rf {} + 2>/dev/null || true
	find terraform -name '.terraform.lock.hcl' -delete 2>/dev/null || true
