.PHONY: build test vet fmt check

build:
	./scripts/build.sh

test:
	GO111MODULE=on go test -race ./...

vet:
	GO111MODULE=on go vet ./...

fmt:
	gofmt -l .
	terraform fmt -recursive

check: vet test fmt
