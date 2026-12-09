# nosql-load-test

Load-test three functionally identical HTTP backends against a [Valkey](https://valkey.io)
key-value store, from a local web page, under the same CPU and memory limits:

| Backend | Stack |
|---------|-------|
| **Go**      | Gin + valkey-go |
| **Rust**    | Axum + tokio + redis + mimalloc |
| **Express** | Express 5 on Node.js + iovalkey |

Everything runs in one Alpine-based Docker image: the web UI, a load generator, Valkey and all three
backends. No `--privileged` flag or extra capabilities are needed.

What it measures is the *HTTP framework + DB client path* of each stack. It doesn't benchmark Valkey itself.

## How it works

1. Open the page and pick a backend, **single-** or **multi-threaded** mode, and a CPU and memory cap
   (each at most 80 % of what the container has).
2. Enter a number of **writes** and/or **reads**, a read hit %, the number of concurrent clients and a payload size.
3. Click **Execute**. The backend starts on its own CPU cores, warms up, and then runs exactly the
   requested operations while CPU and memory are sampled.
4. Read the results: throughput, latency percentiles and histogram, CPU time, peak memory,
   hits vs. mock responses, Valkey stats, and per-second charts. Every run is saved, so earlier
   runs can be compared side by side.

- **A write** stores a JSON item under a new UUID v4 and increments a counter, atomically (`MULTI`/`EXEC`).
- **A read** fetches an item by UUID. If no item exists for that UUID, the backend returns a mock item.
  A database error never returns a mock; it returns 503.
- **Clear** empties the database with `FLUSHDB ASYNC`. Valkey unlinks the keys and frees the memory in the
  background, and nothing is overwritten.

## Quick start (Docker)

```sh
git clone <repo-url> nosql-load-test && cd nosql-load-test

# Build the image (pinned Alpine 3.24, Go 1.26, Rust 1.96, Node 24, Valkey 9.0)
docker build -f docker/Dockerfile -t nosql-load-test:dev \
  --build-arg GIT_SHA="$(git rev-parse --short HEAD)" .

# Run it. Results are written to ./results on the host.
mkdir -p results
docker run --rm -p 127.0.0.1:8000:8000 \
  --user "$(id -u):$(id -g)" \
  -v "$PWD/results:/results" \
  nosql-load-test:dev
```

Then open <http://localhost:8000>.

`make image` and `make run` do the same two steps.

## Docker commands

### Build

```sh
# Standard build
docker build -f docker/Dockerfile -t nosql-load-test:dev .

# Record the git commit in every result
docker build -f docker/Dockerfile -t nosql-load-test:dev \
  --build-arg GIT_SHA="$(git rev-parse --short HEAD)" .

# Rebuild from scratch (ignore the layer cache)
docker build --no-cache -f docker/Dockerfile -t nosql-load-test:dev .
```

### Run

```sh
# Foreground; Ctrl-C stops it (an active run is aborted and still saved)
docker run --rm -p 127.0.0.1:8000:8000 --user "$(id -u):$(id -g)" \
  -v "$PWD/results:/results" nosql-load-test:dev

# In the background
docker run -d --name nosql-load-test -p 127.0.0.1:8000:8000 --user "$(id -u):$(id -g)" \
  -v "$PWD/results:/results" nosql-load-test:dev

docker logs -f nosql-load-test     # follow logs (runner, Valkey and backend output)
docker stop nosql-load-test        # graceful stop: aborts an active run and saves it
docker rm nosql-load-test
```

- **`-p 127.0.0.1:8000:8000`** publishes the UI only on localhost. Drop `127.0.0.1:` to expose it on your
  network. The UI has no authentication.
- **`--user "$(id -u):$(id -g)"`** lets the container write to `./results` as you. Without it, the
  container runs as its built-in user `bench` (uid 10001), which needs write access to the mounted folder.
- Create `./results` before the first run. Otherwise Docker creates it owned by root.

### Choose how much of the machine the test gets

The runner detects the container's CPU and memory allocation, then splits cores as follows:
- Valkey gets 1 core.
- The load generator gets about a quarter of the cores.
- The backend under test gets the rest.

Caps entered in the UI may be at most 80 % of the allocation.

```sh
# Give the whole test 8 specific cores and 8 GiB of memory
docker run --rm -p 127.0.0.1:8000:8000 --user "$(id -u):$(id -g)" \
  -v "$PWD/results:/results" \
  --cpuset-cpus 0-7 --memory 8g \
  nosql-load-test:dev

# Reserve 2 cores for the load generator (default: max(1, cores/4))
docker run --rm -p 127.0.0.1:8000:8000 --user "$(id -u):$(id -g)" \
  -v "$PWD/results:/results" \
  -e LOADGEN_CORES=2 \
  nosql-load-test:dev
```

Prefer `--cpuset-cpus` to `--cpus`. Pinning needs whole cores, and a `--cpus` quota is shared
by every process in the container (Valkey and the load generator included). Use at least
4 cores for meaningful multi-threaded results. With fewer, the UI warns that results are not isolated.

### Use the API instead of the UI

```sh
# Environment: detected allocation, maximum caps, limits mode, component versions
curl -s localhost:8000/api/env

# Start a run
curl -s -X POST localhost:8000/api/runs -H 'Content-Type: application/json' -d '{
  "backend": "rust", "mode": "multi", "cpu_limit": 2, "mem_limit_mib": 512,
  "writes": 50000, "reads": 50000, "read_hit_pct": 80,
  "concurrency": 64, "payload_bytes": 256 }'

curl -s localhost:8000/api/runs                    # history (and the active run id)
curl -s localhost:8000/api/runs/<run_id>           # live state, or the full summary when done
curl -sN localhost:8000/api/runs/<run_id>/events   # live progress (server-sent events)
curl -s -X POST localhost:8000/api/runs/<run_id>/abort
curl -s localhost:8000/api/db                      # key count, items:count, memory used
curl -s -X POST localhost:8000/api/clear           # empty the database (FLUSHDB ASYNC)
```

### Configuration (environment variables)

Pass these with `-e NAME=value`:

| Variable | Default | Purpose |
|----------|---------|---------|
| `LOADGEN_CORES` | max(1, cores/4) | Cores reserved for the load generator |
| `LISTEN_ADDR` | `:8000` | Address of the UI and API inside the container |
| `RESULTS_DIR` | `/results` | Where runs are written inside the container |
| `BACKEND_PORT` | `8080` | Port the backend under test uses inside the container |
| `VALKEY_ADDR` | unset | Use an external Valkey (`host:port`) instead of the bundled one |

### Clean up

```sh
docker rmi nosql-load-test:dev
docker builder prune      # remove build cache
```

## Results

Each run is saved in `results/<run-id>/`:

- **`summary.json`:** every metric, the request, the configuration and the environment. The schema is
  versioned by `schema_version`.
- **`timeseries.csv`:** per-second throughput, errors, p99 latency, CPU % and memory.
- **`env.json`:** CPU and memory allocation, limits mode, and the versions of every component.

## How limits are enforced

The container needs no special privileges. The runner picks a mode at startup and records it with every result:

- **`affinity` (default):**
  - The backend is pinned to whole CPU cores.
  - Its memory (summed over all of its processes) is checked every 50 ms. If it goes over the cap, the
    backend is killed and the run is marked `mem_cap_exceeded`.
- **`cgroup`:** used only when the host already lets the container manage its own cgroups. It adds
  fractional CPU caps, kernel-enforced memory limits and CPU throttling stats.

Runs from different modes are not directly comparable. The compare view flags them.

## Fair comparison

- All three backends implement the same API ([`contract/openapi.yaml`](contract/openapi.yaml)) and
  pass the same black-box conformance tests.
- They run one at a time, as release builds, with no request logging and no response caching.
- Each uses one Valkey connection per thread, and they share the same body limit and fail-fast
  error handling.
- An optimisation is applied to all three or to none.

## Local development (without Docker)

You need Go 1.26, Rust 1.96 (with a C toolchain for mimalloc), Node.js 24 with npm, Valkey 9.0 and make.
On Alpine:

```sh
doas apk add go rust cargo build-base nodejs npm valkey make rustfmt rust-clippy
```

```sh
make build         # build every backend and the runner into ./bin
make conformance   # API contract tests: every backend x single/multi
make smoke         # 1k writes + 1k reads per backend x mode through the runner
make lint          # gofmt/vet, cargo fmt/clippy, node --check
make run-local     # start the UI on http://localhost:8000 without Docker
```

## Repository layout

```
backends/{go,rust,express}/   the three services under test
contract/openapi.yaml         the API every backend implements
contract/conformance/         black-box conformance tests
runner/                       UI, API, load generator, limits and metrics (Go)
docker/Dockerfile             multi-stage Alpine image
scripts/smoke.sh              smoke test used by `make smoke`
```

## License

GPL-3.0. See [LICENSE](LICENSE).
