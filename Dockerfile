ARG BUILDPLATFORM
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /source
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/asterisk-bridge ./cmd/asterisk-bridge

# Claude Code is not part of the image: the bridge installs the pinned
# official build into /data at first start.
FROM debian:bookworm-slim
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
