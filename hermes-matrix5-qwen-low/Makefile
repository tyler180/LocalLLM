BINARY := bin/tag-enforcer-bootstrap
ZIP    := bin/tag-enforcer.zip

.PHONY: build package test vet fmt clean

build:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o $(BINARY) ./cmd/tag-enforcer

package: build
	zip -j $(ZIP) $(BINARY)

test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	gofmt -w .
	terraform fmt -recursive

clean:
	rm -rf bin/