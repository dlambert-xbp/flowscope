# syntax=docker/dockerfile:1.7
#
# Multi-stage build for cmd/ingest.
#
# Stage 1: build a static Go binary from the module rooted at the
# repository top level. The build context (set in docker-compose.yml)
# is the repo root, not the cmd/ingest directory.
# Stage 2: ship a minimal distroless image with only the binary.

FROM golang:1.26-alpine AS build

WORKDIR /src

# Cache the module graph independently of source changes.
COPY go.mod go.sum ./
RUN go mod download

# Source.
COPY cmd ./cmd
COPY internal ./internal

# Static, stripped, no symbols. CGO disabled — we don't link any C deps.
ARG VERSION=dev
ENV CGO_ENABLED=0
RUN go build \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -trimpath \
      -o /out/ingest \
      ./cmd/ingest

FROM gcr.io/distroless/static:nonroot AS runtime

COPY --from=build /out/ingest /ingest

USER nonroot:nonroot
# 5514 is device syslog. Devices send to 514; the port mapping (compose)
# or the Service (Helm) maps it here, because this image runs as nonroot
# and cannot bind a port below 1024.
EXPOSE 2055/udp 4739/udp 6343/udp 5514/udp 9100/tcp 9110/tcp

ENTRYPOINT ["/ingest"]
