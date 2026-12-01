.PHONY: build test fmt snapshot release-check

build:
	go build -o bin/schemy ./cmd/schemy

test:
	go test ./...

fmt:
	gofmt -w cmd internal

snapshot:
	goreleaser release --snapshot --clean

release-check:
	goreleaser check
