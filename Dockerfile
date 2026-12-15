FROM golang:1.26-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/btseeder ./cmd/btseeder

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata transmission-daemon
WORKDIR /app
COPY --from=builder /out/btseeder /usr/local/bin/btseeder
VOLUME ["/data"]
EXPOSE 8080 51413/tcp 51413/udp
ENV BT_DATA_DIR=/data \
    BT_LISTEN=:8080 \
    BT_PORT=51413 \
    BT_TR_MODE=managed
ENTRYPOINT ["/usr/local/bin/btseeder"]
