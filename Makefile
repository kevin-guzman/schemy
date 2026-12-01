.PHONY: build test fmt

build:
	go build -o bin/schemy ./cmd/schemy

test:
	go test ./...

fmt:
	gofmt -w cmd internal
