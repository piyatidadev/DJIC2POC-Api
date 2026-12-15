# syntax=docker/dockerfile:1.7
FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/c2-server ./cmd/c2-server

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/c2-server /c2-server
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/c2-server"]
