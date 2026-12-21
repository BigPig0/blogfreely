GO          ?= go
VERSION     ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0)
TAGS        ?= libsqlite3
BIN         ?= blogfreely
# out-of-source build directory: code root / build / <project>
BUILD_DIR   ?= ../build/$(BIN)
INSTALL_BIN ?= $(HOME)/install/bin
LDFLAGS     := -s -w -X main.version=$(VERSION)

.PHONY: all build install test vet cover run clean

all: build

build:
	mkdir -p $(BUILD_DIR)
	GOMAXPROCS=1 $(GO) build -p 1 -trimpath -tags $(TAGS) -ldflags "$(LDFLAGS)" -o $(BUILD_DIR)/$(BIN) ./cmd/blogfreely

install: build
	install -D -m 0755 $(BUILD_DIR)/$(BIN) $(INSTALL_BIN)/$(BIN)

test:
	GOMAXPROCS=1 $(GO) test -p 1 -tags $(TAGS) ./...

vet:
	GOMAXPROCS=1 $(GO) vet -tags $(TAGS) ./...

cover:
	GOMAXPROCS=1 $(GO) test -p 1 -tags $(TAGS) -coverprofile=coverage.out ./...
	$(GO) tool cover -func=coverage.out | tail -n 1

run: build
	$(BUILD_DIR)/$(BIN) serve -config blogfreely.json

clean:
	rm -f $(BUILD_DIR)/$(BIN) coverage.out
	rm -rf dist
