.PHONY: all build test test-race vet fmt fmt-check lambda package clean

BINARY_DIR := build
LAMBDA_BIN := $(BINARY_DIR)/bootstrap/bootstrap
LAMBDA_ZIP := $(BINARY_DIR)/tag-compliance-lambda.zip

all: fmt-check vet test lambda

## Build and vet the Go module.
build:
	go build ./...

## Run unit tests (no AWS credentials or network required).
test:
	go test ./...

## Run unit tests with the race detector.
test-race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)

## Cross-compile the Lambda binary and package it for provided.al2023.
lambda: $(LAMBDA_ZIP)

$(LAMBDA_ZIP): $(LAMBDA_BIN)
	cd $(BINARY_DIR)/bootstrap && zip -q ../tag-compliance-lambda.zip bootstrap

$(LAMBDA_BIN): $(shell find . -name '*.go' -not -path './build/*') go.mod go.sum
	mkdir -p $(BINARY_DIR)/bootstrap
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" \
		-o $(LAMBDA_BIN) ./cmd/tag-compliance-lambda

## Convenience: build the zip into the path the example expects.
package: lambda
	@mkdir -p examples/multi-account/../../build

clean:
	rm -rf $(BINARY_DIR)