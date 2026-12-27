# One image per harness: build with --target claude, codex or opencode.

ARG BUILDPLATFORM
ARG CODEX_VERSION=0.172.0
ARG CODEX_SHA256_AMD64=9675313ed4bec5e1dcc99a399cb6eee4b7bc269536a36a6a2df207202737c9d7
ARG CODEX_SHA256_ARM64=0eebb5d265b0d03bb7fe1ab86b53ea78e4a21a0b3e6d3f2de576ae46d97082d0
ARG CODEX_CODE_MODE_HOST_SHA256_AMD64=20b0a4bcf332415a5997914c943d04af6c3627af0c379fdbf65400550e352bb4
ARG CODEX_CODE_MODE_HOST_SHA256_ARM64=b6637ebaa353ea3a934d40e3751289a9a39ed81cf96fe3fa3afea11e3840dc68
ARG OPENCODE_VERSION=2.5.1
ARG OPENCODE_SHA512_AMD64=534346e687d5b1c327a19a036acf4d51f67ee9d0dcdba4e6d72841069711d8b8a8b5e2f3cb87722a3c585454c58d2d148a7aa228b9f48897db0f31b85d438d8e
ARG OPENCODE_SHA512_ARM64=d8267457415de5b7b80752be7a1f41f1421283e2f189f5e5c2c88e306082819b3061ea95acf2eeed76d7034f96624fec0000bab327547abf18271a04249c0ca4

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

# The official Codex app server and code-mode host releases, checked against
# their digests. Models with tool_mode=code_mode_only route MCP calls through
# codex-code-mode-host.
FROM fetch AS codex-download
ARG TARGETARCH
ARG CODEX_VERSION
ARG CODEX_SHA256_AMD64
ARG CODEX_SHA256_ARM64
ARG CODEX_CODE_MODE_HOST_SHA256_AMD64
ARG CODEX_CODE_MODE_HOST_SHA256_ARM64
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) triple=x86_64; sum="$CODEX_SHA256_AMD64"; host_sum="$CODEX_CODE_MODE_HOST_SHA256_AMD64" ;; \
      arm64) triple=aarch64; sum="$CODEX_SHA256_ARM64"; host_sum="$CODEX_CODE_MODE_HOST_SHA256_ARM64" ;; \
      *) echo "no Codex build for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    curl -fsSL -o /tmp/codex.tar.gz "https://github.com/openai/codex/releases/download/rust-v${CODEX_VERSION}/codex-app-server-${triple}-unknown-linux-musl.tar.gz"; \
    echo "$sum  /tmp/codex.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/codex.tar.gz -C /tmp; \
    install -m 0755 "/tmp/codex-app-server-${triple}-unknown-linux-musl" /out/codex-app-server; \
    curl -fsSL -o /tmp/codex-code-mode-host.tar.gz "https://github.com/openai/codex/releases/download/rust-v${CODEX_VERSION}/codex-code-mode-host-${triple}-unknown-linux-musl.tar.gz"; \
    echo "$host_sum  /tmp/codex-code-mode-host.tar.gz" | sha256sum -c -; \
    tar -xzf /tmp/codex-code-mode-host.tar.gz -C /tmp; \
    install -m 0755 "/tmp/codex-code-mode-host-${triple}-unknown-linux-musl" /out/codex-code-mode-host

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
COPY --from=codex-download /out/codex-code-mode-host /usr/local/bin/codex-code-mode-host
ENV ASTERISK_HARNESS=codex ASTERISK_HARNESS_VERSION=$CODEX_VERSION

FROM base AS opencode
ARG OPENCODE_VERSION
COPY --from=opencode-download /out/opencode /usr/local/bin/opencode
ENV ASTERISK_HARNESS=opencode ASTERISK_HARNESS_VERSION=$OPENCODE_VERSION
