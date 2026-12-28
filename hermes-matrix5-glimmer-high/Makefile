# Local verification only. None of these targets contact AWS.
#   make test          go test -race ./...
#   make vet           go vet ./...
#   make build         scripts/build.sh (build/tag-compliance.zip)
#   make tf-validate   terraform init -backend=false && validate (example)
#   make check         all of the above

.PHONY: test vet build tf-fmt tf-validate check

test:
	go test -race ./...

vet:
	go vet ./...

build:
	bash scripts/build.sh

tf-fmt:
	terraform fmt -recursive terraform

tf-validate:
	cd terraform/examples/complete && terraform init -backend=false && terraform validate

check: vet test build tf-fmt tf-validate
	@echo "all local checks passed"
