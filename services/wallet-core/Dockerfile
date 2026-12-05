FROM golang:1.25-alpine AS builder
ENV GOTOOLCHAIN=auto
RUN apk add --no-cache git ca-certificates
WORKDIR /src
COPY services/wallet-core/go.mod services/wallet-core/go.sum ./
RUN go mod download
COPY services/wallet-core/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/wallet-core ./cmd/api

FROM alpine:3.21
RUN apk add --no-cache ca-certificates wget
WORKDIR /app
COPY --from=builder /out/wallet-core /app/wallet-core
COPY migrations /app/migrations
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["/app/wallet-core"]
