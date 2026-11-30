export DOCKER_HOST ?= unix://$(HOME)/.orbstack/run/docker.sock

# Pinned proto toolchain (plan 2026-11-30-services-split, Global Constraints "Versions"). Pure Go, built from
# source into bin/tools (gitignored): no global install, no Docker image, no BSR at generate time.
BUF_VERSION                := v1.75.0
PROTOC_GEN_GO_VERSION      := v1.36.12
PROTOC_GEN_GO_GRPC_VERSION := v1.6.2

TOOLS_DIR   := $(CURDIR)/bin/tools
TOOLS_STAMP := $(TOOLS_DIR)/.stamp-$(BUF_VERSION)-$(PROTOC_GEN_GO_VERSION)-$(PROTOC_GEN_GO_GRPC_VERSION)
PROTO_DIR   := $(CURDIR)/../proto
BUF         := PATH="$(TOOLS_DIR):$$PATH" $(TOOLS_DIR)/buf

.PHONY: test test-int build lint tools proto proto-check

test:
	go test ./...

# the guard's int suite runs under both GUARD_QUEUE_SOURCE values: projection (the default, in ./...) and wrpg (the
# rollback; plan services-split Task 14 ruling 4)
test-int:
	go test -tags int ./...
	GUARD_TEST_QUEUE_SOURCE=wrpg go test -tags int -count=1 ./internal/guard

build:
	go build -o bin/ ./cmd/...

lint:
	go vet ./...

tools: $(TOOLS_STAMP)

$(TOOLS_STAMP):
	rm -rf $(TOOLS_DIR) && mkdir -p $(TOOLS_DIR)
	# buf needs a newer go than the repo's minimum: GOTOOLCHAIN=auto fetches it into the module cache
	for pkg in github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION) \
		google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION) \
		google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION); do \
		(cd $(TOOLS_DIR) && GOWORK=off GOFLAGS= CGO_ENABLED=0 GOBIN=$(TOOLS_DIR) go install $$pkg) || exit 1; \
	done
	touch $@

# proto: lint, then regenerate gen/ from ../proto (stale files of removed protos are deleted first).
proto: tools
	cd $(PROTO_DIR) && $(BUF) lint
	rm -rf gen/dticket
	cd $(PROTO_DIR) && $(BUF) generate

# proto-check: lint, breaking (FILE rules) against main once main has a proto module, regenerate, and fail
# when gen/ differs from git (modified, deleted or new untracked files). Stage new generated files first.
proto-check: proto
	@if git -C $(PROTO_DIR) cat-file -e main:proto/buf.yaml 2>/dev/null; then \
		echo "buf breaking --against main"; \
		cd $(PROTO_DIR) && $(BUF) breaking --against '../.git#branch=main,subdir=proto'; \
	else echo "buf breaking: main has no proto module yet, skipped"; fi
	git diff --exit-code -- gen/
	@untracked=$$(git ls-files --others --exclude-standard -- gen/); \
	if [ -n "$$untracked" ]; then echo "generated files not in git:"; echo "$$untracked"; exit 1; fi
