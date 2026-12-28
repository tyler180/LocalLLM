.PHONY: all build test vet fmt fmt-check check clean package

GOFLAGS ?=

all: check

## Build the Lambda deployment zip (dist/tag-compliance-lambda.zip).
package:
	./scripts/build.sh

## Compile everything.
build:
	go build ./...

## Run the full test suite with the race detector.
test:
	go test -race ./...

## Run go vet.
vet:
	go vet ./...

## Format all Go code.
fmt:
	gofmt -w .

## Fail if any Go file is unformatted.
fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "unformatted files:"; echo "$$out"; exit 1; fi

## terraform fmt + validate (init -backend=false) for every module/example.
## Builds the Lambda zip first because examples/basic hashes it.
terraform-check: package
	terraform fmt -recursive -check
	@for dir in modules/tag-pipeline modules/tagging-role examples/basic; do \
		echo "== $$dir =="; \
		(cd $$dir && terraform init -backend=false -input=false >/dev/null && terraform validate); \
	done

## Everything CI would run.
check: fmt-check vet test terraform-check

clean:
	go clean
	rm -rf dist/
	@for dir in modules/tag-pipeline modules/tagging-role examples/basic; do \
		rm -rf $$dir/.terraform; \
	done