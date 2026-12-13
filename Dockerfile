# syntax=docker/dockerfile:1.7

# Download yt-dlp in its own stage, so editing the source doesn't download it
# again. A cached build keeps the yt-dlp it downloaded first: set
# YTDLP_VERSION, or build with --no-cache, to get a newer one.
FROM --platform=$BUILDPLATFORM alpine:3.24 AS ytdl
RUN apk --no-cache add wget ca-certificates
ARG YTDLP_VERSION=latest
RUN if [ "$YTDLP_VERSION" = "latest" ]; then \
        url="https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp"; \
    else \
        url="https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp"; \
    fi && \
    wget -O /usr/bin/yt-dlp "$url" && \
    chmod a+rx /usr/bin/yt-dlp

# Runs on the build machine and cross-compiles for the target platform, so
# building an amd64 image on an arm64 machine doesn't compile under emulation
FROM --platform=$BUILDPLATFORM golang:1.26 AS builder
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH}

WORKDIR /build

# Download modules in their own layer, which only changes with go.mod and go.sum
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

# Pass with --build-arg to stamp the version and commit into the binary
ARG TAG=nightly
ARG COMMIT=""
ENV TAG=${TAG} COMMIT=${COMMIT}

# Cache mounts keep Go's build cache between image builds, so a rebuild only
# compiles the packages that changed
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    make build

# Alpine 3.24 will go EOL on 2028-05-01
FROM alpine:3.24

WORKDIR /app

# deno is required for yt-dlp (ref: https://github.com/yt-dlp/yt-dlp/issues/14404)
RUN apk --no-cache add ca-certificates python3 py3-pip ffmpeg tzdata libc6-compat deno

RUN chmod 777 /usr/local/bin
COPY --from=ytdl    /usr/bin/yt-dlp            /usr/local/bin/youtube-dl
COPY --from=builder /build/bin/podsync         /app/podsync
COPY --from=builder /build/html/index.html     /app/html/index.html

ENTRYPOINT ["/app/podsync"]
CMD ["--no-banner"]
