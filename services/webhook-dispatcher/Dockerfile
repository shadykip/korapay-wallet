FROM golang:1.25-alpine AS builder
ENV GOTOOLCHAIN=auto
RUN apk add --no-cache git ca-certificates
WORKDIR /src
COPY services/webhook-dispatcher/go.mod services/webhook-dispatcher/go.sum ./
RUN go mod download
COPY services/webhook-dispatcher/ ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/webhook-dispatcher ./cmd/worker

FROM alpine:3.21
RUN apk add --no-cache ca-certificates wget
WORKDIR /app
COPY --from=builder /out/webhook-dispatcher /app/webhook-dispatcher
EXPOSE 8081
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8081/healthz || exit 1
ENTRYPOINT ["/app/webhook-dispatcher"]
