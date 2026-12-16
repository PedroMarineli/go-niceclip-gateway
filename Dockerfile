# Multi-stage Dockerfile para go-niceclip-gateway
FROM golang:1.22-alpine AS builder

WORKDIR /workspace
COPY go-niceclip-pkg ./go-niceclip-pkg
COPY go-niceclip-gateway ./go-niceclip-gateway

WORKDIR /workspace/go-niceclip-pkg
RUN go test ./... -v

WORKDIR /workspace/go-niceclip-gateway
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w" -o /out/go-niceclip-gateway ./cmd/gateway

FROM alpine:3.19
RUN apk add --no-cache ffmpeg ca-certificates tzdata wget && \
    addgroup -g 10001 -S niceclip && \
    adduser -u 10001 -S niceclip -G niceclip
WORKDIR /app
COPY --from=builder --chown=niceclip:niceclip /out/go-niceclip-gateway /app/go-niceclip-gateway
RUN mkdir -p /app/data && chown -R niceclip:niceclip /app

USER niceclip
EXPOSE 8000
ENTRYPOINT ["/app/go-niceclip-gateway"]

