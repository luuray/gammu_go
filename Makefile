BINARY := gammu-smsd-go
BIN_DIR := bin
DIST_DIR := dist
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
DEB_VERSION ?= 0.1.$(shell git rev-list --count HEAD 2>/dev/null || echo 0).git.$(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build build-linux-arm64 package-deb package-deb-amd64 package-deb-arm64 test vet docker-build install clean

all: vet test build

## Build binary on Linux with CGo + libgammu enabled
build:
	@mkdir -p $(BIN_DIR)
	CGO_ENABLED=1 go build -v -ldflags "$(LDFLAGS)" -o $(BIN_DIR)/$(BINARY) ./cmd/gammu-smsd-go

## Run static analysis
vet:
	go vet ./...

## Run all unit tests with race detector
test:
	go test -v -race ./...

## Build Linux Docker image (compiles real libgammu CGo inside Debian Bookworm)
docker-build:
	docker build --build-arg VERSION=$(VERSION) -t gammu-smsd-go:$(VERSION) .

## Cross-compile production Debian aarch64 (linux/arm64) CGo binary via Docker into dist/
build-linux-arm64:
	@mkdir -p $(DIST_DIR)
	docker run --rm --platform linux/arm64 -v "$(CURDIR):/src" -w /src golang:bookworm sh -c \
		"apt-get update && apt-get install -y --no-install-recommends build-essential pkg-config libgammu-dev && \
		CGO_ENABLED=1 GOOS=linux GOARCH=arm64 go build -v -trimpath -ldflags '$(LDFLAGS)' -o /src/$(DIST_DIR)/$(BINARY)-linux-arm64 ./cmd/gammu-smsd-go"

## Build production Debian amd64 (x86_64) .deb package via Docker into dist/
package-deb-amd64:
	@mkdir -p $(DIST_DIR)
	docker run --rm --platform linux/amd64 -v "$(CURDIR):/src" -w /src \
		-e GOTOOLCHAIN=auto -e DEB_VERSION="$(DEB_VERSION)" -e ARCH=amd64 golang:bookworm sh -c \
		"apt-get update && apt-get install -y --no-install-recommends build-essential pkg-config libgammu-dev && \
		CGO_ENABLED=1 GOOS=linux GOARCH=amd64 go build -v -trimpath -ldflags '-s -w -X main.version=$(DEB_VERSION)' -o /src/$(DIST_DIR)/$(BINARY)-linux-amd64 ./cmd/gammu-smsd-go && \
		sh /src/deploy/deb/build-deb.sh"

## Build production Debian arm64 (aarch64) .deb package via Docker into dist/
package-deb-arm64:
	@mkdir -p $(DIST_DIR)
	docker run --rm --platform linux/arm64 -v "$(CURDIR):/src" -w /src \
		-e GOTOOLCHAIN=auto -e DEB_VERSION="$(DEB_VERSION)" -e ARCH=arm64 golang:bookworm sh -c \
		"apt-get update && apt-get install -y --no-install-recommends build-essential pkg-config libgammu-dev && \
		CGO_ENABLED=1 GOOS=linux GOARCH=arm64 go build -v -trimpath -ldflags '-s -w -X main.version=$(DEB_VERSION)' -o /src/$(DIST_DIR)/$(BINARY)-linux-arm64 ./cmd/gammu-smsd-go && \
		sh /src/deploy/deb/build-deb.sh"

## Build both amd64 (x86_64) and arm64 (aarch64) Debian packages into dist/
package-deb: package-deb-amd64 package-deb-arm64

## Install binary and systemd service on Linux host (requires sudo)
install: build
	install -m 0755 $(BIN_DIR)/$(BINARY) /usr/local/bin/$(BINARY)
	install -d -m 0750 -o gammu-smsd -g gammu-smsd /etc/gammu-smsd-go
	@if [ ! -f /etc/gammu-smsd-go/config.yaml ]; then \
		install -m 0640 -g gammu-smsd config.example.yaml /etc/gammu-smsd-go/config.yaml; \
		echo "Installed example config to /etc/gammu-smsd-go/config.yaml (please edit before starting)"; \
	fi
	install -m 0644 deploy/gammu-smsd-go.service /etc/systemd/system/gammu-smsd-go.service
	systemctl daemon-reload
	@echo "Run: sudo systemctl enable --now gammu-smsd-go"

clean:
	rm -rf $(BIN_DIR)
