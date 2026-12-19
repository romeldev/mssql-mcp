BINARY := bin/mssql-mcp
VERSION ?= dev

.PHONY: build test vet fmt clean

build:
	go build -ldflags "-X main.version=$(VERSION)" -o $(BINARY) ./cmd/mssql-mcp

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

clean:
	rm -rf bin
