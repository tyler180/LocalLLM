# Build and packaging for the tag-compliance Lambda.
#
# The Lambda runs on the provided.al2023 custom runtime, so the Go binary
# is compiled for linux and packaged as `bootstrap` inside a zip.

GO            ?= go
ZIP           ?= zip
BUILD_DIR     := build
BINARY        := $(BUILD_DIR)/bootstrap
ZIP_PATH      := $(BUILD_DIR)/bootstrap.zip
LAMBDA_ARCH   ?= arm64

.PHONY: all build test test-race vet fmt fmt-check clean package

all: fmt-check vet test-race build

## fmt: format all Go code
fmt:
	gofmt -w .

## fmt-check: fail if any file is unformatted
fmt-check:
	@unformatted=$$(gofmt -l . | grep -v '^$$' || true); \
	if [ -n "$$unformatted" ]; then \
		echo "unformatted files:"; echo "$$unformatted"; exit 1; \
	fi

## vet: static analysis
vet:
	$(GO) vet ./...

## test: run unit tests
test:
	$(GO) test ./...

## test-race: run unit tests with the race detector
test-race:
	$(GO) test -race ./...

## build: compile the Lambda binary and package it as build/bootstrap.zip
build: $(ZIP_PATH)

$(BINARY):
	mkdir -p $(BUILD_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(LAMBDA_ARCH) $(GO) build -trimpath -ldflags="-s -w" -o $(BINARY) ./cmd/tag-compliance

$(ZIP_PATH): $(BINARY)
	cd $(BUILD_DIR) && $(ZIP) -q bootstrap.zip bootstrap
	@echo "packaged $$PWD/$(ZIP_PATH)"

## package: alias for build
package: build

## clean: remove build artifacts
clean:
	rm -rf $(BUILD_DIR)