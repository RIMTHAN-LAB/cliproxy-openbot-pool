# CLIProxyAPI with the openbot-pool plugin, both built by the same Go toolchain.
FROM golang:1.26-bookworm AS build
ARG CLIPROXY_VERSION=v8.1.20
RUN git clone --depth 1 --branch ${CLIPROXY_VERSION} https://github.com/router-for-me/CLIProxyAPI /cpa
WORKDIR /cpa
RUN CGO_ENABLED=1 go build -buildvcs=false -ldflags="-s -w -X 'main.Version=${CLIPROXY_VERSION}'" -o /out/CLIProxyAPI ./cmd/server/
WORKDIR /plugin
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY pool ./pool
RUN CGO_ENABLED=1 go build -buildmode=c-shared -o /out/openbot-pool.so . && rm -f /out/openbot-pool.h

FROM debian:bookworm
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata curl && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/CLIProxyAPI /CLIProxyAPI/CLIProxyAPI
COPY --from=build /out/openbot-pool.so /CLIProxyAPI/plugins/openbot-pool.so
COPY deploy/config.template.yaml deploy/entrypoint.sh /CLIProxyAPI/
WORKDIR /CLIProxyAPI
EXPOSE 8317
ENTRYPOINT ["/CLIProxyAPI/entrypoint.sh"]
