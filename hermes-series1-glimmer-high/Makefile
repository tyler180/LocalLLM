.PHONY: build package test vet fmt check terraform-fmt terraform-init-validate tidy clean

# Build the Lambda binary for Linux/arm64 (provided.al2023).
build:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o build/bootstrap ./cmd/lambda

# Build and zip as build/tag-compliance.zip for Terraform.
package: build
	cd build && zip -j tag-compliance.zip bootstrap
	@ls -lh build/tag-compliance.zip

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w ./cmd ./internal

check: fmt vet
	go test -race ./...

terraform-fmt:
	terraform fmt -recursive terraform/

# Validate the example without a backend and without applying anything.
# Requires the AWS provider to be downloadable; if the provider cannot be
# fetched (offline), this target will fail honestly.
terraform-init-validate:
	cd terraform/examples/complete && terraform init -backend=false && terraform validate

tidy:
	go mod tidy

clean:
	rm -rf build
