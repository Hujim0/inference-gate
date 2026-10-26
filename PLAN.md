# Inference gate plan

## Goal and scope

Build a small Go reverse proxy in this repository. Clients use it instead of
calling Ollama or vLLM directly. It reads the existing Linux `~/.gamestatus`
cache and prevents new model work while gaming, while preserving admitted
requests and their streaming responses. One binary, Go standard library only.

This iteration implements admission control, status, streaming, draining,
configuration, a user systemd unit, and automated integration and binary end-to-end
tests. It does not install or activate anything on ellis. Model unloading and
event hooks are subsequent work: blocking admission alone does not free GPU RAM.

## Policy

- Read the local Linux cache at startup and every two seconds. Reopen after atomic
  replacement; never read `/mnt/c` on the request path.
- Cache parsed state in memory. Check timestamp freshness at every admission,
  even if the watcher stalls. Missing, invalid, unknown, stale, and future state
  block new work and remain distinguishable in status/error reasons.
- Source timestamps must be no older than 90 seconds, cache timestamps no older
  than 10 seconds; future timestamps are invalid. Follow the existing producer's
  quoted-title format without evaluating shell text.
- Active state blocks at the next observation, with no activation debounce.
- Require 30 seconds of continuously observed fresh inactivity to open. This
  also applies at startup and after an unknown state. Unknown/active observations
  reset the delay. The delay is configurable for tests and deployments.
- Reject blocked requests with HTTP 503, a JSON error code, and Retry-After.
  Never maintain a pending inference queue.
- Admit/count requests under the same mutex used by state changes; count until
  the proxy handler has finished streaming, including error/cancellation paths.
  Already admitted requests continue when game mode starts.
- Expose local `/gate/status` and `/gate/health`. Exact GET/HEAD backend metadata
  paths may bypass the gate; all other routes and methods require admission.
- SIGTERM closes admission, stops the listener, and drains streams with a bounded
  timeout. Restart always reconciles the state file; no persisted open mode.

## Implementation sequence

- [x] Initialize this independent Git repository and write this plan.
- [x] Implement a bounded strict snapshot parser and freshness validation.
- [x] Implement synchronized policy, in-memory admission, and request counts.
- [x] Add a streaming reverse proxy, connection/buffer reuse, and status routes.
- [x] Add CLI configuration, graceful shutdown, systemd example, and README.
- [x] Run unit/integration tests with the race detector. Cover malformed states,
   atomic replacements, freshness, debounce, streaming, drain, cancellation,
   metadata routing, backend failure, and concurrent transitions.
- [x] Build and run the actual binary against an instrumented HTTP backend for
   end-to-end checks: gaming, recovery, stale cache, restart, and shutdown.
- [x] Measure idle RSS/CPU and request overhead locally, document measurements and
   their limits, and leave the repository ready for review.

## Follow-up work

- After admission is verified with a real backend, add Ollama/vLLM adapters that
  release model resources only once admitted requests have drained. Coordinate
  unloading and reopening under one policy so loading cannot race unloading.
- Add serialized, bounded, idempotent policy event hooks for broadcasts/service
  controls. Report restriction and resource-release success separately from
  detection; do not claim memory has been released merely because admission closed.
- Route all intended AI clients through the gate, validate actual gaming and GPU
  memory release on ellis, then enable the user service when requested.
- Broader WSL CPU/RAM limits require a separate explicit resource policy.

## Verification record

Completed locally on CachyOS x86-64 using Go 1.27.1, 2026-10-21:

- `make check`: `go vet ./...` and `go test -race -count=1 ./...` passed.
- `make integration`: HTTP integration tests passed with the race detector.
  Coverage includes atomic replacement and watcher recovery, admission races,
  SSE/NDJSON flushing and drain, downstream cancellation, backend disconnects,
  metadata/mutation routing, malformed/expired/future state, and stale admission
  without a watcher refresh. A FIFO state path is rejected without hanging.
- `make e2e`: the race-instrumented CLI child was built and exercised over real
  localhost HTTP sockets. Streaming continues through gaming activation; new
  native and OpenAI requests get correctly shaped 503 errors without backend
  calls; restoration is delayed; stale/missing state blocks; active state is
  reconciled on restart; backend failure returns 502; SIGTERM drains or cancels
  at its deadline. Invalid CLI configurations are rejected.
- Gate package statement coverage: 97.5%. The CLI is exercised by subprocess
  tests, which are not included in that package coverage figure.
- Parser fuzz run: 268,309 executions with no failures in approximately six
  seconds (`-fuzztime=5s`, including worker shutdown).
- `make build`: stripped, statically linked Linux executable, 7,200,928 bytes.
  `go list -m all` lists this module only; no external Go modules are required.
- The systemd unit passed `systemd-analyze --user verify` using a temporary copy
  whose executable path points at the built local binary. The template's normal
  `%h/.local/bin/inference-gate` path requires installation before verification
  there.
- Idle process measured 12,196 KiB RSS and seven OS threads. A six-second sample
  with live polling recorded less than one 10 ms CPU accounting tick. This is
  a local observation, not a memory cap or an ellis measurement.
- Admission benchmark: about 70 ns and zero allocations; small localhost HTTP
  benchmark: about 51 µs direct and 126 µs gated. Full benchmark context and
  reproduction commands are in README.md.

The independent repository uses branch `main`. No remote or publication is
configured. Live Ollama/vLLM models, model unloading, and GPU memory release
remain follow-up work.

### Deployment on ellis (2026-10-22)

- Copied the built binary to `~/.local/bin/inference-gate`; SHA-256 matches the
  local build. Installed `deploy/inference-gate.service` under the user's
  systemd directory, enabled it, and verified it stays active with zero restarts.
- The listener is `127.0.0.1:11435`. While the detector reported
  `active=true game="ZenlessZoneZero"`, `/gate/status` reported
  `blocked/game_active`. Live POST requests to `/api/generate` and
  `/v1/chat/completions` both returned HTTP 503 with the expected client-specific
  error shape and `Retry-After: 2`.
- No inference clients were redirected. No backend was listening at the
  configured Ollama address `127.0.0.1:11434` at deployment; inference requests
  will return 502 until a backend is started there. The gate does not start or
  stop a backend, unload models, or release GPU memory.

### Docker build-only workflow (2026-10-26)

- `make build-docker`: Docker Buildx 0.38.1 built the Linux/amd64 artifact with
  the official Go 1.27.3 Alpine image and exported it to `bin/inference-gate`.
  The BuildKit `scratch` target exports only the executable; no runtime image was
  launched and the existing ellis service was not modified.
- The 7,217,312-byte static binary passed a live health/status and SIGTERM smoke
  check. A missing state file reported `state_unavailable` and kept the gate
  blocked. See README.md for the build command and platform override.
