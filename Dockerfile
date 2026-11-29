# One image per harness: build with --target claude, codex or opencode.

ARG BUILDPLATFORM
ARG CODEX_VERSION=0.172.0
ARG CODEX_SHA256_AMD64=9675313ed4bec5e1dcc99a399cb6eee4b7bc269536a36a6a2df207202737c9d7
ARG CODEX_SHA256_ARM64=0eebb5d265b0d03bb7fe1ab86b53ea78e4a21a0b3e6d3f2de576ae46d97082d0
ARG OPENCODE_VERSION=2.4.2
ARG OPENCODE_SHA512_AMD64=8b1176874ea9f7d2c402b78fd03453a97d888012e428d6e744d36b064d1ae34938f12571de5d18c5c24e1dda2e8e25d69bdecae0b8d65d0edf092d271f0da55c
ARG OPENCODE_SHA512_ARM64=3822b417079d254432636a1a7e99d26aee8599df4a90bbe4aba7f68762e1e8316245287a148bad6db0627106e02559738162711bd077dec8e61384c1bb0ff161

FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /source
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/asterisk-bridge ./cmd/asterisk-bridge

FROM --platform=$BUILDPLATFORM debian:bookworm-slim AS fetch
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir /out

# The official Codex app server release, checked against its digest.
FROM fetch AS codex-download
ARG TARGETARCH
ARG CODEX_VERSION
ARG CODEX_SHA256_AMD64
ARG CODEX_SHA256_ARM64
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) triple=x86_64; sum="$CODEX_SHA256_AMD64" ;; \
      arm64) triple=aarch64; sum="$CODEX_SHA256_ARM64" ;; \
      *) echo "no Codex build for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/codex.tar.gz "https://github.com/openai/codex/releases/download/rust-v${CODEX_VERSION}/codex-app-server-${triple}-unknown-linux-musl.tar.gz"; \
    echo "$sum  /tmp/codex.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/codex.tar.gz -C /tmp; \
    install -m 0755 "/tmp/codex-app-server-${triple}-unknown-linux-musl" /out/codex-app-server

# The official OpenCode release from npm, checked against its integrity.
FROM fetch AS opencode-download
ARG TARGETARCH
ARG OPENCODE_VERSION
ARG OPENCODE_SHA512_AMD64
ARG OPENCODE_SHA512_ARM64
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) arch=x64; sum="$OPENCODE_SHA512_AMD64" ;; \
      arm64) arch=arm64; sum="$OPENCODE_SHA512_ARM64" ;; \
      *) echo "no OpenCode build for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/opencode.tgz "https://registry.npmjs.org/@opencode/cli-linux-${arch}/-/cli-linux-${arch}-${OPENCODE_VERSION}.tgz"; \
    echo "$sum  /tmp/opencode.tgz" | sha512sum -c -; \
    tar -xzf /tmp/opencode.tgz -C /tmp; \
    install -m 0755 /tmp/package/bin/opencode /out/opencode

FROM debian:bookworm-slim AS base
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --uid 10001 bridge \
    && mkdir /data \
    && chown bridge /data
COPY --from=build /out/asterisk-bridge /usr/local/bin/asterisk-bridge
USER bridge
ENV HOME=/home/bridge ASTERISK_DATA_DIR=/data
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/asterisk-bridge"]

# Claude Code is not part of the image: the bridge installs the pinned
# official build into /data at first start.
FROM base AS claude
ENV ASTERISK_HARNESS=claude

FROM base AS codex
ARG CODEX_VERSION
COPY --from=codex-download /out/codex-app-server /usr/local/bin/codex-app-server
ENV ASTERISK_HARNESS=codex ASTERISK_HARNESS_VERSION=$CODEX_VERSION

FROM base AS opencode
ARG OPENCODE_VERSION
COPY --from=opencode-download /out/opencode /usr/local/bin/opencode
ENV ASTERISK_HARNESS=opencode ASTERISK_HARNESS_VERSION=$OPENCODE_VERSION
