.PHONY: test install

GOBIN ?= $(HOME)/.local/bin

test:
	go test ./...

install:
	GOBIN="$(GOBIN)" go install ./cmd/nl-test
