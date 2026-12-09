BINARY := gammu-smsd-go
BIN_DIR := bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: all build test vet docker-build install clean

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

## Install binary and systemd service on Linux host (requires sudo)
install: build
	install -m 0755 $(BIN_DIR)/$(BINARY) /usr/local/bin/$(BINARY)
	install -d -m 0750 /etc/gammu-smsd-go
	@if [ ! -f /etc/gammu-smsd-go/config.yaml ]; then \
		install -m 0640 config.example.yaml /etc/gammu-smsd-go/config.yaml; \
		echo "Installed example config to /etc/gammu-smsd-go/config.yaml (please edit before starting)"; \
	fi
	install -m 0644 deploy/gammu-smsd-go.service /etc/systemd/system/gammu-smsd-go.service
	systemctl daemon-reload
	@echo "Run: sudo systemctl enable --now gammu-smsd-go"

clean:
	rm -rf $(BIN_DIR)
