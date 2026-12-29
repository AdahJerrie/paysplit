# syntax=docker/dockerfile:1
# Three images from one file:
#   api      the server (default; small, no shell, runs as a non-root user)
#   migrate  goose plus the migration files, for the one-shot schema step
#   test     the Go toolchain and the source, for `make test` in compose
# Build one with: docker build --target migrate -t paysplit-migrate .

FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Static binary, no cgo, so it runs on a distroless base.
RUN CGO_ENABLED=0 go build -trimpath -tags netgo -ldflags '-s -w' -o /out/api ./cmd/api
# The same goose version as the Makefile and render.yaml.
RUN CGO_ENABLED=0 GOBIN=/out go install github.com/pressly/goose/v3/cmd/goose@v3.30.2

FROM golang:1.26 AS test
WORKDIR /src
RUN apt-get update && apt-get install -y --no-install-recommends make && rm -rf /var/lib/apt/lists/*
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# `make test` reads TEST_DATABASE_URL from the environment (compose sets it).
CMD ["make", "test"]

FROM gcr.io/distroless/static-debian12:nonroot AS migrate
COPY --from=build /out/goose /goose
COPY db/migrations /migrations
ENTRYPOINT ["/goose", "-dir", "/migrations", "postgres"]
# The connection string is the argument: ["$DATABASE_URL", "up"] in compose.

FROM gcr.io/distroless/static-debian12:nonroot AS api
COPY --from=build /out/api /api
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/api"]
