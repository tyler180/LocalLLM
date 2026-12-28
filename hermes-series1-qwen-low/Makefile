.PHONY: all build package test fmt vet lint tf-fmt tf-init tf-validate clean

GO        ?= go
LDFLAGS   ?= -s -w
BIN       := build/bootstrap
ZIP       := build/tag-compliance.zip
GOOS      ?= linux
GOARCH    ?= arm64

all: fmt vet test package tf-fmt tf-validate

build:
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/tag-compliance

package: build
	mkdir -p build
	rm -f $(ZIP)
	zip -j $(ZIP) $(BIN) >/dev/null
	@echo "packaged $(ZIP) ($$($(GO) version))"

test:
	$(GO) test -race ./...

fmt:
	$(GO) fmt ./...
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)

vet:
	$(GO) vet ./...

tf-fmt:
	terraform fmt -recursive terraform

tf-init:
	cd terraform/examples/basic && terraform init -backend=false

tf-validate: tf-init
	cd terraform/examples/basic && terraform validate

clean:
	rm -rf build
