# Build stage
FROM golang:1.27-alpine AS builder

# Short git commit to stamp into the binary. CI (see .github/workflows/docker.yml)
# passes the full SHA via --build-arg BUILD_COMMIT; locally it is derived from
# the checkout below, falling back to "dev".
ARG BUILD_COMMIT=dev

WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN apk add --no-cache git \
    && COMMIT="${BUILD_COMMIT}" \
    && if [ "$COMMIT" = "dev" ]; then \
         COMMIT=$(git -c safe.directory='*' rev-parse --short=7 HEAD 2>/dev/null || echo dev); \
       fi \
    && CGO_ENABLED=0 GOOS=linux go build -ldflags="-s -w -X main.BuildCommit=${COMMIT}" -o goroute ./cmd/goroute

# Runtime stage: scratch container for ultra-minimal size (~15MB total)
FROM alpine:latest

RUN apk --no-cache add ca-certificates
WORKDIR /root/

COPY --from=builder /app/goroute /usr/local/bin/goroute

EXPOSE 8128
VOLUME ["/root/.goroute"]

ENTRYPOINT ["goroute", "serve", "--port", "8128"]
