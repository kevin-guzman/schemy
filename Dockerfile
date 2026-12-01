
# Build stage
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS builder

WORKDIR /src

ARG TARGETOS
ARG TARGETARCH

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 \
    GOOS=$TARGETOS \
    GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" \
    -o /out/schemy ./cmd/schemy

# Runtime stage
FROM alpine:3.23

RUN apk add --no-cache ca-certificates

COPY --from=builder /out/schemy /usr/local/bin/schemy

ENTRYPOINT ["/usr/local/bin/schemy"]
