.PHONY: all fmt vet test race build clean tf-fmt tf-validate

all: fmt vet race build

fmt:
	gofmt -w . && gofmt -l .

vet:
	go vet ./...

test:
	go test ./...

race:
	go test -race ./...

build:
	./scripts/build.sh

tf-fmt:
	terraform fmt -recursive terraform

tf-validate: tf-fmt
	cd terraform/modules/tag-pipeline && terraform init -backend=false -input=false && terraform validate
	cd terraform/modules/member-tagging-role && terraform init -backend=false -input=false && terraform validate
	cd terraform/example && terraform init -backend=false -input=false && terraform validate

clean:
	rm -rf build
	go clean -testcache