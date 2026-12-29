# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/wiiu-web ./cmd/web
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/wiiu-ftp-worker ./cmd/ftp-worker

FROM alpine:3.21 AS web
RUN apk add --no-cache ca-certificates tzdata curl wget
COPY --from=builder /out/wiiu-web /usr/local/bin/wiiu-web
EXPOSE 8840
ENV LISTEN_ADDR=":8840" \
    DATA_DIR="/data" \
    DOWNLOADS_DIR="/downloads"
ENTRYPOINT ["/usr/local/bin/wiiu-web"]

FROM alpine:3.21 AS ftp-worker
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /out/wiiu-ftp-worker /usr/local/bin/wiiu-ftp-worker
ENV DATA_DIR="/data" \
    DOWNLOADS_DIR="/downloads"
ENTRYPOINT ["/usr/local/bin/wiiu-ftp-worker"]
