# Build stage: static binaries, no cgo.
FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ ./cmd/...

# Runtime stage: distroless, non-root, no shell. Image is a few MB.
FROM gcr.io/distroless/static-debian12:nonroot
WORKDIR /app
COPY --from=build /out/ /app/
COPY configs/ /app/configs/
EXPOSE 8080
ENTRYPOINT ["/app/gateway"]
CMD ["-config", "/app/configs/docker.json"]
