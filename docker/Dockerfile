# syntax=docker/dockerfile:1
# One Alpine image: runner (UI + load generator) + Valkey + Go, Rust and Express backends.
# All versions pinned; they are exported as VERSION_* and recorded in every result.
# Build from the repo root:  docker build -f docker/Dockerfile -t nosql-load-test .

ARG ALPINE_IMAGE=alpine:3.24

# ---------------------------------------------------------------- Go: backend + runner
FROM ${ALPINE_IMAGE} AS go-build
RUN apk add --no-cache go=1.26.11-r0
ENV CGO_ENABLED=0 GOFLAGS=-trimpath GOTOOLCHAIN=local
WORKDIR /src
COPY backends/go/go.mod backends/go/go.sum backends/go/
RUN cd backends/go && go mod download
COPY runner/go.mod runner/go.sum runner/
RUN cd runner && go mod download
COPY backends/go backends/go
RUN cd backends/go && go build -ldflags="-s -w" -o /out/go-server .
COPY runner runner
RUN cd runner && go build -ldflags="-s -w" -o /out/runner ./cmd/runner

# ---------------------------------------------------------------- Rust backend (musl)
FROM ${ALPINE_IMAGE} AS rust-build
RUN apk add --no-cache rust=1.96.1-r0 cargo=1.96.1-r0 build-base=0.5-r4
WORKDIR /src
COPY backends/rust/Cargo.toml backends/rust/Cargo.lock ./
# Cache dependencies with a stub main.
RUN mkdir src && echo 'fn main(){}' > src/main.rs && cargo build --release --locked && rm -rf src
COPY backends/rust/src src
RUN touch src/main.rs && cargo build --release --locked && cp target/release/server /out-server

# ---------------------------------------------------------------- Express backend
FROM ${ALPINE_IMAGE} AS node-build
RUN apk add --no-cache nodejs=24.22.3-r0 npm=11.12.1-r0
WORKDIR /app
COPY backends/express/package.json backends/express/package-lock.json ./
RUN npm ci --omit=dev --no-audit --no-fund
COPY backends/express/server.js ./

# ---------------------------------------------------------------- final image
FROM ${ALPINE_IMAGE}
RUN apk add --no-cache valkey=9.0.8-r0 nodejs=24.22.3-r0 tini=0.19.0-r3 \
 && adduser -D -H -u 10001 bench \
 && mkdir -p /results && chown bench:bench /results

COPY --from=go-build   /out/go-server  /opt/bench/go/server
COPY --from=rust-build /out-server     /opt/bench/rust/server
COPY --from=node-build /app            /opt/bench/express
COPY --from=go-build   /out/runner     /usr/local/bin/runner

ARG GIT_SHA=unknown
ENV GIT_SHA=${GIT_SHA} \
    RESULTS_DIR=/results \
    LISTEN_ADDR=:8000 \
    VERSION_ALPINE=3.24 \
    VERSION_GO=1.26.11 \
    VERSION_RUST=1.96.1 \
    VERSION_NODEJS=24.22.3 \
    VERSION_VALKEY=9.0.8 \
    VERSION_GIN=1.12.0 \
    VERSION_VALKEY_GO=1.0.80 \
    VERSION_AXUM=0.8.9 \
    VERSION_REDIS_RS=1.8.3 \
    VERSION_MIMALLOC_RS=0.1.52 \
    VERSION_EXPRESS=5.3.0 \
    VERSION_IOVALKEY=0.4.0

USER bench
EXPOSE 8000
VOLUME ["/results"]
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/runner"]
