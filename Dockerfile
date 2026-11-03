# syntax=docker/dockerfile:1

# Built on the build host's platform and cross-compiled, so an amd64 image builds
# fast on any runner.
FROM --platform=$BUILDPLATFORM golang:1.27.3-trixie AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG SHA=unknown

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath \
      -ldflags "-s -w -X github.com/danielbooth-cloud/omni-infra-provider-lxd/internal/version.Tag=${VERSION} -X github.com/danielbooth-cloud/omni-infra-provider-lxd/internal/version.SHA=${SHA}" \
      -o /out/omni-infra-provider-lxd ./cmd/omni-infra-provider-lxd

# static: no libc needed (CGO off); it still carries CA certificates, which the
# image factory download needs. nonroot runs as uid 65532, so mounted certificate
# and key files must be readable by that uid.
FROM gcr.io/distroless/static-debian13:nonroot

COPY --from=build /out/omni-infra-provider-lxd /omni-infra-provider-lxd

LABEL org.opencontainers.image.source=https://github.com/danielbooth-cloud/omni-infra-provider-lxd \
      org.opencontainers.image.description="Sidero Omni infrastructure provider for LXD" \
      org.opencontainers.image.licenses=MIT

ENTRYPOINT ["/omni-infra-provider-lxd"]
