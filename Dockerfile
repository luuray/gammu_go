# Multi-stage Linux build with real libgammu-dev CGo compilation
FROM golang:1.23-bookworm AS builder

RUN apt-get update && apt-get install -y --no-install-recommends \
    build-essential \
    pkg-config \
    libgammu-dev \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=docker
RUN CGO_ENABLED=1 go build -v -ldflags "-s -w -X main.version=${VERSION}" -o /out/gammu-smsd-go ./cmd/gammu-smsd-go

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    libgammu8 \
    ca-certificates \
    tzdata \
    && rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/gammu-smsd-go /usr/local/bin/gammu-smsd-go
COPY config.example.yaml /etc/gammu-smsd-go/config.example.yaml

ENTRYPOINT ["/usr/local/bin/gammu-smsd-go"]
CMD ["-config", "/etc/gammu-smsd-go/config.yaml"]
