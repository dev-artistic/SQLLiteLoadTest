# See AGENTS.md §8. Local targets need: go, cargo (rust), node/npm, valkey-server.
IMAGE    ?= nosql-load-test:dev
GIT_SHA  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BIN      := $(CURDIR)/bin
VALKEY_SERVER ?= valkey-server
export GOTOOLCHAIN := local

.PHONY: help build build-go build-rust build-express build-runner image run run-local \
        conformance smoke lint clean

help:
	@echo "build        build all backends + runner into ./bin (local toolchains)"
	@echo "conformance  contract tests: every backend x {single,multi}"
	@echo "smoke        1k writes + 1k reads per backend x mode through the runner"
	@echo "lint         gofmt/vet, cargo fmt/clippy, node --check"
	@echo "image        docker build"
	@echo "run          docker run the image (UI on http://localhost:8000)"
	@echo "run-local    run the runner from ./bin without docker"

build: build-go build-rust build-express build-runner

build-go:
	cd backends/go && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o $(BIN)/go-server .

build-rust:
	cd backends/rust && cargo build --release --locked && install -D target/release/server $(BIN)/rust-server

build-express:
	cd backends/express && npm ci --omit=dev --no-audit --no-fund

build-runner:
	cd runner && CGO_ENABLED=0 go build -trimpath -o $(BIN)/runner ./cmd/runner

conformance: build-go build-rust build-express
	@set -e; cd contract/conformance; for mode in single multi; do \
	  echo "== go $$mode";      VALKEY_SERVER=$(VALKEY_SERVER) BENCH_MODE=$$mode BACKEND_CMD=$(BIN)/go-server   go test -count=1 ./...; \
	  echo "== rust $$mode";    VALKEY_SERVER=$(VALKEY_SERVER) BENCH_MODE=$$mode BACKEND_CMD=$(BIN)/rust-server go test -count=1 ./...; \
	  echo "== express $$mode"; VALKEY_SERVER=$(VALKEY_SERVER) BENCH_MODE=$$mode BACKEND_CMD="node server.js" BACKEND_DIR=$(CURDIR)/backends/express go test -count=1 ./...; \
	done

smoke: build
	VALKEY_SERVER=$(VALKEY_SERVER) BIN=$(BIN) ./scripts/smoke.sh

lint:
	gofmt -l backends/go runner contract/conformance | (! grep .)
	cd backends/go && go vet ./...
	cd runner && go vet ./...
	cd contract/conformance && go vet ./...
	cd backends/rust && cargo fmt --check && cargo clippy --release --locked -- -D warnings
	node --check backends/express/server.js && node --check runner/web/static/app.js

image:
	docker build -f docker/Dockerfile --build-arg GIT_SHA=$(GIT_SHA) -t $(IMAGE) .

run:
	mkdir -p results
	docker run --rm -p 127.0.0.1:8000:8000 --user $$(id -u):$$(id -g) \
	  -v $(CURDIR)/results:/results $(IMAGE)

run-local: build
	RESULTS_DIR=$(CURDIR)/results VALKEY_SERVER=$(VALKEY_SERVER) GIT_SHA=$(GIT_SHA) \
	BACKEND_GO_CMD=$(BIN)/go-server BACKEND_RUST_CMD=$(BIN)/rust-server \
	BACKEND_EXPRESS_CMD="node server.js" BACKEND_EXPRESS_DIR=$(CURDIR)/backends/express \
	LISTEN_ADDR=127.0.0.1:8000 $(BIN)/runner

clean:
	rm -rf $(BIN) backends/rust/target
