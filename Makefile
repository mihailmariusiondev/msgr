# msgr needs GOEXPERIMENT=jsonv2 (mautrix's dependency) and the sqlite_fts5 tag (message search).
# CGO_CFLAGS silences a C warning-as-error in the bundled SQLite; -trimpath keeps the builder's home path out of the binary.
export GOEXPERIMENT := jsonv2
TAGS := sqlite_fts5
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

build:
	CGO_ENABLED=1 CGO_CFLAGS=-Wno-error=missing-braces go build -trimpath -tags $(TAGS) -ldflags "-X main.version=$(VERSION)" -o msgr ./cmd/msgr

test:
	go test -tags $(TAGS) ./...

vet:
	go vet -tags $(TAGS) ./...

# dist builds the Linux release tarball (mise's github: backend picks it up from a GitHub release).
dist: build
	mkdir -p dist
	tar --owner=0 --group=0 --numeric-owner --sort=name -czf dist/msgr-$(VERSION)-linux-amd64.tar.gz msgr LICENSE THIRD_PARTY_NOTICES.md README.md

install: build
	install -m 0755 msgr $(or $(PREFIX),$(HOME)/.local)/bin/msgr

.PHONY: build test vet dist install
