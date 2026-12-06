GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.1.0)
TAGS    ?= libsqlite3
BIN     ?= blogfreely
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build test vet run clean

all: build

build:
	GOMAXPROCS=1 $(GO) build -p 1 -trimpath -tags $(TAGS) -ldflags "$(LDFLAGS)" -o $(BIN) ./cmd/blogfreely

test:
	GOMAXPROCS=1 $(GO) test -p 1 -tags $(TAGS) ./...

vet:
	GOMAXPROCS=1 $(GO) vet -tags $(TAGS) ./...

run: build
	./$(BIN) serve -config blogfreely.json

clean:
	rm -f $(BIN)
	rm -rf dist
