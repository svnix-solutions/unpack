# Developer tasks. The protobuf tools are pinned and installed into .tools/, so everyone generates the same code.

BUF_VERSION := v1.76.0
PROTOC_GEN_GO_VERSION := v1.36.12
PROTOC_GEN_GO_GRPC_VERSION := v1.5.1

# Relative, as make targets can't hold the spaces a checkout path may have. Run make from the repo root.
TOOLS := .tools
TOOLS_STAMP := $(TOOLS)/.$(BUF_VERSION)-$(PROTOC_GEN_GO_VERSION)-$(PROTOC_GEN_GO_GRPC_VERSION)

.PHONY: proto proto-check

# Regenerate the Go code for api/pb and pkg/distlock/grpc from their .proto files.
proto: $(TOOLS_STAMP)
	PATH="$$PWD/$(TOOLS):$$PATH" buf generate --path api/pb --path pkg/distlock/grpc --exclude-path api/pb/vendor

# Fail if the checked-in generated code doesn't match the .proto files.
proto-check: proto
	git diff --exit-code -- '*.pb.go'

$(TOOLS_STAMP):
	rm -rf $(TOOLS) && mkdir -p $(TOOLS)
	GOBIN="$$PWD/$(TOOLS)" go install github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)
	GOBIN="$$PWD/$(TOOLS)" go install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	GOBIN="$$PWD/$(TOOLS)" go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@$(PROTOC_GEN_GO_GRPC_VERSION)
	touch $@
