# Download yt-dlp in its own stage, so editing the source doesn't download it
# again. A cached build keeps the yt-dlp it downloaded first: set
# YTDLP_VERSION, or build with --no-cache, to get a newer one.
FROM alpine:3.24 AS ytdl
RUN apk --no-cache add wget ca-certificates
ARG YTDLP_VERSION=latest
RUN if [ "$YTDLP_VERSION" = "latest" ]; then \
        url="https://github.com/yt-dlp/yt-dlp/releases/latest/download/yt-dlp"; \
    else \
        url="https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/yt-dlp"; \
    fi && \
    wget -O /usr/bin/yt-dlp "$url" && \
    chmod a+rx /usr/bin/yt-dlp

FROM golang:1.26 AS builder

ENV TAG="nightly"
ENV COMMIT=""

WORKDIR /build

COPY . .

RUN make build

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
