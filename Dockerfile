# 听个栗子 — multi-stage build, static Go binary, no Node needed.
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY index.html mihome.css mihome.js online.js icon.png ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /tinggelizi .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata wget su-exec \
 && addgroup -S tinggelizi && adduser -S -G tinggelizi -h /data tinggelizi \
 && mkdir -p /data /music && chown -R tinggelizi:tinggelizi /data /music
COPY --from=build /tinggelizi /usr/local/bin/tinggelizi
ENV BIND_ADDR=0.0.0.0 \
    DATA_DIR=/data \
    MUSIC_DIR=/music \
    TZ=Asia/Shanghai
VOLUME ["/data"]
EXPOSE 9528 9529
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:9528/healthz || exit 1
ENTRYPOINT ["/bin/sh", "-c", "mkdir -p /data && chown -R tinggelizi:tinggelizi /data && exec su-exec tinggelizi /usr/local/bin/tinggelizi"]
