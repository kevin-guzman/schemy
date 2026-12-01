
# Build stage
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS builder

WORKDIR /src

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 \
    GOOS=$TARGETOS \
    GOARCH=$TARGETARCH \
    go build -trimpath -buildvcs=false \
    -ldflags="-s -w \
      -X github.com/kevin-guzman/schemy/internal/buildinfo.Version=${VERSION} \
      -X github.com/kevin-guzman/schemy/internal/buildinfo.Commit=${COMMIT} \
      -X github.com/kevin-guzman/schemy/internal/buildinfo.Date=${BUILD_DATE}" \
    -o /out/schemy ./cmd/schemy

# Runtime stage
FROM alpine:3.23

RUN apk add --no-cache ca-certificates

COPY --from=builder /out/schemy /usr/local/bin/schemy

USER 65532:65532

ENTRYPOINT ["/usr/local/bin/schemy"]
