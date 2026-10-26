# inference-gate

A small Go reverse proxy that pauses new local AI work while a game is active.
It reads the Linux cache produced by the existing `gamestatus` WSL daemon,
keeps parsed state in memory, and forwards
admitted requests to one Ollama or vLLM backend. Standard library only.

```text
Windows detector → WSL gamestatus cache → ~/.gamestatus
                                               ↓
AI clients → inference-gate :11435 → backend :11434 (Ollama)
                                          or :8000 (vLLM)
```

This version controls admission. Existing generations continue, and loaded
models retain their memory. Model unloading and policy hooks are follow-up work
in [PLAN.md](PLAN.md). Nothing is automatically installed or enabled by building.

## Build and run

Linux/WSL, a current Go toolchain supporting Go 1.23 or newer, and Make:

```sh
make build
./bin/inference-gate
```

To build the same standalone binary using Docker instead of installing Go on
the host, use Docker Buildx and Make:

```sh
make build-docker
```

This compiles in the official `golang:1.27.3-alpine` builder stage, exports the
binary to `bin/inference-gate`, and does not start a container or install the
service. The final Docker build stage is only an artifact export stage. The
default target is `linux/amd64`; choose another Go-supported target, for example
`make build-docker DOCKER_PLATFORM=linux/arm64`. Use the regular `make build`
target when building natively with Go.

Defaults: listen on `127.0.0.1:11435`, forward to `http://127.0.0.1:11434`, read
`$HOME/.gamestatus`, poll every two seconds, reopen after 30 seconds of fresh
inactive state. An absent state file starts the gate blocked; health/status still
work. The existing `gamestatus` daemon must update the Linux cache regularly.

For vLLM:

```sh
./bin/inference-gate -backend http://127.0.0.1:8000
```

Point an Ollama client's server URL at `http://127.0.0.1:11435`, or an
OpenAI-compatible client's base URL at `http://127.0.0.1:11435/v1`.
The backend origin flag must have no API path, credentials, query, or fragment.
Request paths, query strings, bodies, authorization headers, backend response
codes, and streaming bytes pass through. Client-supplied forwarded identity
headers are stripped; `HTTP_PROXY` is ignored for backend connections.

The gate has no authentication or TLS listener. Keep the default localhost bind
for local use. All intended clients must use it; direct backend access bypasses
admission. Use a distinct backend address/port so the gate cannot proxy to itself.

| Flag | Default | Purpose |
| --- | --- | --- |
| `-listen` | `127.0.0.1:11435` | Gate HTTP address |
| `-backend` | `http://127.0.0.1:11434` | One backend origin |
| `-state` | `$HOME/.gamestatus` | Local Linux cache path |
| `-poll` | `2s` | Positive polling interval; keep below cache freshness window |
| `-restore-delay` | `30s` | Fresh inactive period before opening; `0s` disables delay |
| `-shutdown-timeout` | `30s` | Process shutdown drain deadline |

## Admission policy

- Fresh `active=true`: reject new work at the next poll, without activation delay.
- Fresh `active=false`: open after the restore delay, including at startup.
- Active or unknown observations reset the delay. A gap that makes the previous
  cached snapshot stale also resets it when a new inactive snapshot arrives.
- Missing, malformed, unknown, stale, or future-dated state: reject new work.
- Requests already admitted finish, including streaming responses. Errors,
  disconnects, and truncated backend streams release their active request count.
- SIGINT/SIGTERM closes admission and drains connections. At the configured
  shutdown deadline, connections are forcibly closed and the process exits with
  an error. Game activation itself never forcibly cancels admitted work.

Polling means a detection change can take up to the gate's polling interval to
be observed, in addition to the Windows detector and WSL cache polling delays.
Very brief changes between samples can be missed. There is no request queue,
automatic retry, model unload, or general CPU/RAM cap in this version.

Blocked work receives HTTP `503`, `Retry-After: 2`, and `Cache-Control: no-store`.
For `/api/*`, errors use Ollama's string `error` field, with extra `type` and
`code` fields. Other paths use an OpenAI-style error object:

```json
{"error":{"message":"Inference is paused: game_active.","type":"inference_gate","code":"game_active"}}
```

An unreachable backend returns `502` with `backend_unavailable`. Backend-originated
error responses pass through unchanged. If a response has already started and
the backend stream breaks, the gate closes the stream rather than replacing
partial output with a successful-looking error body.

Exact GET/HEAD requests to these backend paths bypass admission:

```text
/  /health  /api/version  /api/tags  /api/ps  /v1/models
```

These are metadata/health paths for the supported backends. Queries, encoded
paths, other methods, and all other paths require admission. That includes new
backend endpoints, embeddings, model loading/pulling, and management mutations.
There is no configurable general bypass list.

## Status and state format

`GET /gate/health` returns `{"status":"ok"}` if the gate process is serving;
it does not assert backend availability or open admission.
`GET /gate/status` always reports the gate's own state and never calls a model:

```json
{
  "state": "true",
  "game": "ZenlessZoneZero",
  "mode": "blocked",
  "reason": "game_active",
  "active_requests": 1,
  "drained": false,
  "restore_after_ms": 0,
  "updated_at": 1792612153,
  "cached_at": 1792612154
}
```

`active_requests` counts gated requests until their proxy handlers return;
metadata and gate status requests are excluded. `drained` means that count is zero,
not that the backend has unloaded models. `state` is `true`, `false`, or `unknown`.
Unknown status has an empty game title. Mode is `open` or `blocked`.

Reasons: `inactive`, `game_active`, `restore_delay`, `state_unknown`,
`state_unavailable`, `state_invalid`, `cache_stale`, `cache_timestamp_invalid`,
`source_stale`, `source_timestamp_invalid`, and `shutting_down`.

The cache has four required fields, each once, with LF or CRLF and a final newline:

```ini
active=false
game=""
updated_at=1792612153
cached_at=1792612154
```

The gate bounds reads to 8 KiB, accepts the cache writer's quoted-title escapes
(`\\`, `\"`, `\$`, and `` \` ``), and never evaluates the file as shell code.
Only active states may carry a title. Titles are limited to 2,047 UTF-8 bytes.
Unknown state may have `updated_at=0`.

Cache timestamps over 10 seconds old, known source timestamps over 90 seconds
old, and future timestamps are invalid. Freshness uses Unix seconds to match the
producer; a timestamp exactly 10/90 seconds old remains valid. The restore delay
uses Go's monotonic clock. Every admission rechecks in-memory timestamps, so an
expired snapshot blocks even if file polling stalls. A future clock correction
can temporarily block admission until valid snapshots arrive.

## Optional user service installation

Run these inside the target WSL account after building or copying the Linux binary:

```sh
install -Dm755 bin/inference-gate "$HOME/.local/bin/inference-gate"
install -Dm644 deploy/inference-gate.service \
  "$HOME/.config/systemd/user/inference-gate.service"
# Edit the installed unit's backend/listen flags for vLLM or different ports.
systemctl --user daemon-reload
systemctl --user enable --now inference-gate.service
curl -s http://127.0.0.1:11435/gate/status
journalctl --user -u inference-gate.service
```

The service orders after `gamestatus.service`, but deliberately continues serving
status when the cache daemon is absent. It blocks inference until state is valid.
Idle polling and successful requests do not log; startup, policy changes, and
errors go to stderr/the journal. Unit stop allows 35 seconds for the default
30-second drain; increase both if you choose a longer shutdown timeout.

### Current deployment on ellis

As of 2026-10-22, the stripped binary and this user unit are installed on ellis
(Debian under WSL2). `inference-gate.service` is enabled and running, bound to
`127.0.0.1:11435`. The active game state and both native `/api/*` and
OpenAI-compatible `/v1/*` 503 response formats were checked against the running
service. The deployed binary's SHA-256 matched the local build.

Clients have not been changed to use the gate. The configured default backend,
Ollama at `127.0.0.1:11434`, was not listening at deployment, so inference through
the gate will return `502 backend_unavailable` until a backend is running there.
The gate does not start Ollama or redirect existing client traffic.

## Tests and footprint

```sh
make check          # go vet plus all tests with the race detector
make integration    # HTTP integration tests only, with races checked
make e2e            # build and exercise the actual CLI process
make build          # stripped static Linux binary, no runtime Go installation
make build-docker   # build the binary with Docker Buildx; does not run a container
go test ./internal/gate -run '^$' -bench . -benchmem
```

Race tests require a C compiler/CGO support in the test environment. End-to-end
tests use a race-instrumented child binary and instrumented fake HTTP backends;
they do not download models or require Ollama/vLLM, a GPU, SSH, or systemd.
They cover streaming while blocked, recovery delay, stale/missing cache, restart,
backend failure, graceful drain, forced shutdown, and invalid CLI configuration.
Integration tests also cover atomic file replacement, parser/freshness boundaries,
concurrent admission, cancellation, truncated streams, and metadata routing.

Local measurements on CachyOS x86-64, Ryzen 5 5600H, Go 1.27.1, 2026-10-21:

- Stripped static binary: 7,200,928 bytes (about 6.9 MiB).
- Idle RSS: 12,196 KiB (about 11.9 MiB), seven OS threads. Over a six-second
  sample with live cache polling, CPU usage was below one 10 ms accounting tick;
  this is measurement resolution, not a guarantee of zero CPU use.
- In-memory admission check: about 70 ns, zero allocations.
- Small localhost HTTP requests: about 51 µs direct versus 126 µs through the
  gate (about 75 µs added). These benchmark timings include the test client and
  backend; they are not real model latency measurements.

The proxy reuses backend connections and 32 KiB copy buffers. It does not parse
inference bodies or accumulate responses. Memory grows with concurrent requests,
connections, and Go runtime activity; idle measurements are not a hard cap or a
measurement on ellis. See [PLAN.md](PLAN.md) for verification and remaining work.

Implementation references: Go's
[`httputil.ReverseProxy`](https://pkg.go.dev/net/http/httputil#ReverseProxy), and
[Ollama's native error format](https://github.com/ollama/ollama/blob/main/docs/api/errors.mdx).
