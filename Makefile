# Shared Go tooling builds and releases deployment validation and workspace selection commands.

BINARY := tofu-workflows
CMD := ./cmd/tofu-workflows
RELEASE_BINS := $(BINARY):$(CMD) terrakube-targets:./cmd/terrakube-targets
GO_MK_MODULES := go-build.mk go-release.mk

# Dedicated qualification workflows run the proof packages with their required services.
GO_TEST_TARGETS := ./cmd/... ./internal/...

include bootstrap.mk

test: build

.DEFAULT_GOAL := help
