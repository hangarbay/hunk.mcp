BINARY := hunk-mcp
GO_FILES := $(shell find cmd internal -name '*.go' -not -name '*_test.go')
VERSION ?= v0.1.0
PLATFORMS ?= darwin/arm64 darwin/amd64 linux/amd64 linux/arm64
VERSION_PKG := github.com/hangarbay/hunk.mcp/internal/version
LDFLAGS := -s -w -X $(VERSION_PKG).Version=$(VERSION)

.PHONY: all build test integTest release run install fmt vet clean

all: build

build: unit bin/hunk-mcp

bin/hunk-mcp: $(GO_FILES) | bin
	go build -trimpath -ldflags '$(LDFLAGS)' -o bin/$(BINARY) ./cmd/hunk-mcp

bin:
	mkdir -p bin

test: unit

unit:
	go test ./...

integTest:
	go test -tags=integration ./... -count=1

vet:
	go vet ./...
	go vet -tags=integration ./...

fmt:
	gofmt -l cmd internal 2>/dev/null; exit 0

release: unit
	rm -rf dist
	mkdir -p dist
	for platform in $(PLATFORMS); do \
		os=$${platform%/*}; \
		arch=$${platform#*/}; \
		name=$(BINARY)-$(VERSION)-$$os-$$arch; \
		mkdir -p dist/$$name || exit 1; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags '$(LDFLAGS)' -o dist/$$name/$(BINARY) ./cmd/hunk-mcp || exit 1; \
		tar -C dist/$$name -czf dist/$$name.tar.gz $(BINARY) || exit 1; \
		rm -rf dist/$$name || exit 1; \
	done
	cd dist && for tarball in *.tar.gz; do \
		if command -v sha256sum >/dev/null 2>&1; then sha256sum "$$tarball"; else shasum -a 256 "$$tarball"; fi; \
	done > checksums.txt

run: build
	./bin/$(BINARY) $(ARGS)

BINDIR_DIR ?= /usr/local/bin

install: build
	mkdir -p $(BINDIR_DIR)
	install -m 0755 bin/$(BINARY) $(BINDIR_DIR)/$(BINARY)

clean:
	rm -rf bin dist
