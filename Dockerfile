# Build stage
FROM golang:1.27-alpine AS builder

WORKDIR /app

COPY go.mod ./
RUN go mod download || true

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o goproxy ./cmd/goproxy

# Final stage
FROM alpine:latest

RUN apk --no-cache add ca-certificates wget && \
    addgroup -g 1001 -S goproxy && \
    adduser -u 1001 -S goproxy -G goproxy

WORKDIR /app
COPY --from=builder --chown=goproxy:goproxy /app/goproxy .

USER goproxy

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget --no-verbose --tries=1 --spider http://localhost:8080/health || exit 1

CMD ["./goproxy"]
