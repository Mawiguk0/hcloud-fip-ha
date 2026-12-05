VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build test lint fmt
build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/hcloud-fip-ha ./cmd/hcloud-fip-ha

test:
	go test -race ./...

lint:
	golangci-lint run

fmt:
	golangci-lint fmt
