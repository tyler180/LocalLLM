BIN        := bin
DIST       := dist
LAMBDA_BIN := $(DIST)/bootstrap

.PHONY: all build test vet fmt fmt-check tf-fmt tf-validate clean

all: fmt-check vet test build

## Build the Lambda binary for Linux arm64 and package it.
build: $(LAMBDA_BIN)

$(LAMBDA_BIN): cmd/lambda/main.go $(wildcard internal/*/*.go)
	mkdir -p $(DIST)
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(LAMBDA_BIN) ./cmd/lambda
	@echo "Packaged: $(LAMBDA_BIN) -> point terraform lambda_zip_path at it"

test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l . | grep -v '^$$' || true)" || (echo "gofmt needed:"; gofmt -l .; exit 1)

tf-fmt:
	terraform fmt -recursive

tf-validate:
	cd modules/tag-compliance && terraform init -backend=false -input=false && terraform validate
	cd examples/basic && terraform init -backend=false -input=false && terraform validate

clean:
	rm -rf $(BIN) $(DIST) modules/tag-compliance/.build
	find . -type d -name ".terraform" -prune -exec rm -rf {} +