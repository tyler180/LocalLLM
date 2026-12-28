# Tag pipeline build/check targets. Local-only: nothing here contacts AWS.
GO        ?= go
LDFLAGS   ?= -s -w

.PHONY: all build test vet fmt check package clean

all: check build

build: ## Compile the Lambda binary for arm64 Linux
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o build/bootstrap ./cmd/tagger

package: build ## Produce build/tagger.zip (provided.al2023 layout)
	cd build && zip -q tagger.zip bootstrap

test: ## Run unit tests with the race detector
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...
	gofmt -l -w .

check: vet test ## vet + race tests

clean:
	rm -rf build