# syntax=docker/dockerfile:1.23
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build
ARG VERSION
ARG TARGETOS TARGETARCH

WORKDIR /tmp
RUN git clone --depth 1 --branch ${VERSION} https://github.com/easyp-tech/protoc-gen-easyvalidate.git
WORKDIR /tmp/protoc-gen-easyvalidate
RUN --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -o protoc-gen-easyvalidate -ldflags "-s -w -X main.version=${VERSION}" -trimpath ./cmd/protoc-gen-easyvalidate

FROM scratch
ARG VERSION
COPY --from=build --link /etc/passwd /etc/passwd
COPY --from=build --link --chown=root:root /tmp/protoc-gen-easyvalidate/protoc-gen-easyvalidate /plugin
USER nobody
ENTRYPOINT ["/plugin"]
