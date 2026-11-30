# syntax=docker/dockerfile:1

FROM golang:1.27-bookworm AS builder

RUN apt-get update -qq && \
    apt-get install -y -qq --no-install-recommends libsqlite3-dev pkg-config && \
    rm -rf /var/lib/apt/lists/*

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY cmd/registry ./cmd/registry
COPY internal/registry ./internal/registry

ARG VERSION=dev
ARG COMMIT=unknown
RUN CGO_ENABLED=1 go build -tags libsqlite3 -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
    -o /out/penguin-registry ./cmd/registry

FROM debian:bookworm-slim

RUN apt-get update -qq && \
    apt-get install -y -qq --no-install-recommends ca-certificates libsqlite3-0 && \
    rm -rf /var/lib/apt/lists/* && \
    groupadd --system --gid 10001 penguin-srv && \
    useradd --system --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin penguin-srv

COPY --from=builder /out/penguin-registry /usr/local/bin/penguin-registry

USER 10001:10001
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/penguin-registry"]
CMD ["serve", "--config", "/etc/penguin-registry/config.json"]
