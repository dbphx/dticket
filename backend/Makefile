export DOCKER_HOST ?= unix://$(HOME)/.orbstack/run/docker.sock

.PHONY: test test-int build lint

test:
	go test ./...

test-int:
	go test -tags int ./...

build:
	go build -o bin/ ./cmd/...

lint:
	go vet ./...
