BINARY  := tag-compliance
PKG_DIR := build
OUT     := $(PKG_DIR)/bootstrap.zip
LDFLAGS := -s -w

.PHONY: all build package test race vet fmt fmt-check check tf-fmt tf-init tf-validate clean

all: check package

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(PKG_DIR)/bootstrap ./cmd/tag-compliance

package: build
	cd $(PKG_DIR) && zip -q -X bootstrap.zip bootstrap
	@echo "packaged $(OUT)"

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

check: fmt-check vet race

tf-fmt:
	terraform fmt -recursive terraform

tf-init:
	cd terraform/examples/basic && terraform init -backend=false

tf-validate:
	cd terraform/modules/tag-compliance && terraform init -backend=false && terraform validate
	cd terraform/examples/basic && terraform validate

clean:
	rm -rf $(PKG_DIR)