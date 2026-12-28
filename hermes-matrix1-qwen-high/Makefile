# Build, test, and package the tag compliance pipeline.
# Everything here runs locally; no AWS credentials are read or required.

BINARY  := tag-pipeline-lambda
BUILD   := build
ZIP     := $(BUILD)/$(BINARY).zip
GOFLAGS ?=

.PHONY: all build test race vet fmt package clean

all: fmt vet test package

fmt:
	gofmt -w .
	terraform fmt -recursive terraform

vet:
	go vet ./...

test:
	go test ./...

race:
	go test -race ./...

# Cross-compile for Lambda and package as a deployment zip.
build:
	mkdir -p $(BUILD)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build $(GOFLAGS) -o $(BUILD)/bootstrap ./cmd/tag-pipeline-lambda

package: build
	rm -f $(ZIP)
	(cd $(BUILD) && zip -q $(BINARY).zip bootstrap)
	@echo "packaged: $(ZIP)"

clean:
	rm -rf $(BUILD)