# 听个栗子（原声岛，镜像/二进制名保留 sound-isle） — multi-stage build, static Go binary, no Node needed.
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY index.html mihome.css mihome.js online.js icon.png ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /sound-isle .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates tzdata wget \
 && addgroup -S soundisle && adduser -S -G soundisle -h /data soundisle \
 && mkdir -p /data /music && chown -R soundisle:soundisle /data /music
COPY --from=build /sound-isle /usr/local/bin/sound-isle
ENV BIND_ADDR=0.0.0.0 \
    DATA_DIR=/data \
    MUSIC_DIR=/music \
    TZ=Asia/Shanghai
USER soundisle
VOLUME ["/data"]
EXPOSE 9528 9529
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:9528/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/sound-isle"]
