# syntax=docker/dockerfile:1.23
FROM --platform=$BUILDPLATFORM golang:1.26.3-trixie@sha256:d08bf3ed2bd263088ca8e23fefaf10f1b71769f6932f0a4017ba28d2a5baf001 AS build
ARG VERSION
ARG TARGETOS TARGETARCH

WORKDIR /tmp
RUN git clone --depth 1 --branch ${VERSION} https://github.com/easyp-tech/protoc-gen-mcp.git
WORKDIR /tmp/protoc-gen-mcp
RUN --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -o protoc-gen-mcp -ldflags "-s -w" -trimpath ./cmd/protoc-gen-mcp

FROM scratch
ARG VERSION
COPY --from=build --link /etc/passwd /etc/passwd
COPY --from=build --link --chown=root:root /tmp/protoc-gen-mcp/protoc-gen-mcp /plugin
USER nobody
ENTRYPOINT ["/plugin"]
