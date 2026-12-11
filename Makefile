BINARY := terrakube-queue
CMD := ./cmd/terrakube-queue
GO_MK_MODULES := go-build.mk

GO_TEST_TARGETS := ./cmd/... ./internal/...

include bootstrap.mk

test: build

.DEFAULT_GOAL := help
