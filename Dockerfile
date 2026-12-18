FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS builder
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /out/maplint ./cmd/maplint

FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/dnoe/maplint"
LABEL org.opencontainers.image.description="Zero-float output-shaped webhook mapper, crosswalk validator, renderer & MCP server."
LABEL io.modelcontextprotocol.server.name="io.github.dnoe/maplint"
COPY --from=builder /out/maplint /usr/local/bin/maplint
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/maplint", "mcp"]
