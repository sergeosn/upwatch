# syntax=docker/dockerfile:1
#
# upwatch container image (SPEC §14.2, NFR-10).
# Build with `make docker-build`, which passes VERSION, COMMIT and DATE.

FROM golang:1.25-alpine AS builder

ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown

WORKDIR /src

# Download modules first so this layer is reused while only sources change.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
      -o /out/upwatch ./cmd/upwatch

FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /out/upwatch /upwatch

USER 65532:65532
EXPOSE 8080

HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/upwatch", "healthcheck"]

ENTRYPOINT ["/upwatch"]
CMD ["serve"]
