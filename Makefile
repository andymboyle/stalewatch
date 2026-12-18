# Build, test and release-prep targets for stalewatch. macOS only: the delivery
# probe uses CoreServices (FSEvents) through cgo, so every build needs cgo and
# the macOS SDK (Xcode or the Command Line Tools).
#
#   make            build ./bin/stalewatch for this Mac
#   make test       go test ./...
#   make check      fmt-check + vet + test (what CI runs)
#   make lint       golangci-lint run ./... (CI runs it too; config in .golangci.yml)
#   make universal  ./dist/stalewatch, one arm64+amd64 binary (lipo)
#   make dist       universal binary + tarball + checksum in ./dist
#
# Version, commit and build date are injected with -ldflags -X into
# internal/version; VERSION defaults to the nearest git tag or "dev".

GO       ?= go
PKG      := github.com/andymboyle/stalewatch
VERSION  ?= $(shell git describe --tags --abbrev=0 2>/dev/null | sed 's/^v//' || echo dev)
COMMIT   ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
VERSION  := $(if $(VERSION),$(VERSION),dev)
LDFLAGS  := -s -w -X $(PKG)/internal/version.Version=$(VERSION) -X $(PKG)/internal/version.Commit=$(COMMIT) -X $(PKG)/internal/version.Date=$(DATE)
# Oldest macOS the binaries are linked for: 14.0, the only version tested (and
# the target the Go toolchain's own darwin objects are built for).
MACOSX_DEPLOYMENT_TARGET := 14.0
export MACOSX_DEPLOYMENT_TARGET

.PHONY: all build test vet lint fmt-check check universal dist clean

all: build

build:
	CGO_ENABLED=1 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o bin/stalewatch ./cmd/stalewatch

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

# Needs golangci-lint v2.16 or newer on PATH (override with GOLANGCI_LINT=...).
GOLANGCI_LINT ?= golangci-lint
lint:
	$(GOLANGCI_LINT) run ./...

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

check: fmt-check vet test

# Each slice is built with clang targeting its architecture; both come from the
# same macOS SDK, so this works on Apple Silicon and Intel hosts alike.
universal:
	mkdir -p dist
	CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 CC="clang -arch arm64" $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/stalewatch-arm64 ./cmd/stalewatch
	CGO_ENABLED=1 GOOS=darwin GOARCH=amd64 CC="clang -arch x86_64" $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o dist/stalewatch-amd64 ./cmd/stalewatch
	lipo -create -output dist/stalewatch dist/stalewatch-arm64 dist/stalewatch-amd64
	lipo -info dist/stalewatch

# Code signing and notarization are NOT done here: they need an Apple
# Developer ID. See scripts/release.sh for the documented placeholder steps.
dist: universal
	./scripts/release.sh $(VERSION)

clean:
	rm -rf bin dist
