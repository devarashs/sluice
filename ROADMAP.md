# sluice roadmap

This file is the tracker. Items move as the work moves. Nothing is ticked before
it has been run and demonstrated. The item being worked on is marked
`(in progress)`; a blocked item says what blocks it.

## Target

One Go binary that moves TCP connections between hosts through gates: a plain
forwarder, a TLS entry/receiver pair, and a multiplexed reverse tunnel.
Production grade. Sized for millions of concurrent connections per node on
Ubuntu/Debian x86_64.

## Decisions

Recorded so later work does not relitigate them. The rationale for each lives
beside the code it applies to.

- **Layout.** `cmd/sluice` for the binary, `internal/` for everything else.
- **CLI.** Stdlib `flag` behind a small nested dispatcher: `sluice forward`,
  `sluice tls entry`, `sluice reverse server`. No CLI framework. A server-side
  security binary carries as few dependencies as it can.
- **Config.** JSON via `-config`. `listenAddr` is where a mode listens,
  `targetAddr` is where it dials. Durations are strings such as `"30s"`, sizes
  are strings such as `"64KiB"`. Shared blocks: `limits`, `admin`, `log`,
  `process`.
- **Logging.** Stdlib `log/slog`. Per-connection events at debug level only.
  At millions of connections, per-connection logging is the bottleneck.
- **Metrics.** Prometheus through `client_golang` on an admin listener bound to
  localhost by default, with `pprof` beside it. Operators cannot run millions of
  connections without runtime metrics.
- **Relay.** TCP-to-TCP copies go through `io.Copy` on raw `*net.TCPConn` so
  Linux uses `splice(2)` and holds no user-space buffer. Every other path uses
  small pooled buffers. Per-connection memory is the number that sets capacity.
- **Listeners.** `SO_REUSEPORT` with one acceptor per CPU on Linux, one acceptor
  elsewhere.
- **Limits.** Global concurrency cap as a channel semaphore, which costs no
  memory per slot and lets the accept loop wait for a slot instead of
  accepting and closing. Per-client rate limiting with `x/time/rate` buckets
  held in a bounded LRU, so memory cannot grow with the number of attacking
  addresses. A client is one IPv4 address or one IPv6 /64.
- **Process.** Go 1.19 and later already raise the open-file soft limit to the
  hard limit, so sluice reads the limit, logs it, and warns when it is low. The
  Go memory limit and GC percent are exposed under `process`.
- **Certificates.** Trust is a pin, not a chain: a client holds the exact
  certificate its server presents and accepts nothing else, so hostnames and
  expiry play no part and operators copy one file. Generated certificates are
  ECDSA P-256, valid ten years, keys written 0600 and never overwritten. Both
  ends speak TLS 1.3 only. Skipping verification is only possible through an
  explicit `insecureSkipVerify: true`, logged loudly.
- **Reverse tunnel.** TLS transport with server certificate pinning. A
  pre-shared token compared in constant time inside the TLS session. yamux for
  multiplexing. The client declares its port bindings in the handshake and the
  server binds them per session, which lets many independent clients share a
  server. Reconnect uses capped exponential backoff with jitter. A FIN is carried
  through the tunnel in each direction on its own, so a client that half-closes
  still gets its reply. v0.1.0 closed the connection on the first EOF, and so
  half-close needs both ends newer than that.
  - *Revised from the original plan:* the client was to keep a pool of sessions
    so one TCP connection was not the throughput ceiling. Grouping several TLS
    sessions under one client's binding set needs a client identity the
    protocol does not carry, and one yamux session already multiplexes a very
    large number of streams, so v0.1 uses one session per client connection and
    supports many independent clients. Intra-client session pooling is in the
    backlog; it is an addition, not a redesign.
- **Dependencies.** `hashicorp/yamux`, `prometheus/client_golang`,
  `golang.org/x/sys`, `golang.org/x/time`, `hashicorp/golang-lru/v2`. Nothing
  else without a reason written here first. Tests also use
  `pires/go-proxyproto`, so that the PROXY protocol encoder is checked by a
  parser written by someone else; it is not in the binary.
- **Verification.** Integration tests run on real loopback listeners. CI runs
  them on ubuntu-latest, which is the Linux verification. arm64 binaries are
  cross-compiled and unverified.
- **Git.** One branch per item, small commits, a pull request with green CI
  before merge.

## Phase 1: Foundation

- [x] S1 Repo skeleton and CI gate. `sluice version` and `sluice help` run.
      gofmt, vet, race tests, build, and govulncheck pass in CI on every PR.
- [x] S2 Process, logging, metrics, and admin packages. Open-file limit read
      and warned about, memory limit and GC percent from config, slog setup
      from config, a Prometheus registry with the runtime collectors, and an
      admin listener serving `/healthz`, `/readyz`, `/metrics`, and
      `/debug/pprof/`. Tests prove the endpoints answer, the memory limit is
      applied, and log levels filter.
- [x] S3 Relay package. Bidirectional copy with the splice fast path, pooled
      buffers, idle timeout, half-close propagation, byte counters. Tests cover
      the idle timeout firing, half-close, and both directions closing cleanly.
- [x] S4 Config package. JSON loading, duration and size types, address
      validation, defaults, field-named errors. Tests cover malformed input,
      unknown fields, and every default. Taken ahead of S2 and S3 because
      every package's Config struct needs its value types.
- [x] S5 Listener package. Multi-acceptor with `SO_REUSEPORT` on Linux and a
      fallback elsewhere; the accept loop waits on the concurrency cap and
      applies the per-client rate limit before spending a goroutine; TCP
      keepalive; shutdown drains then cancels. Tests prove the connection past
      the cap waits in the backlog, the rate-limited one is closed, and the
      drain timeout is honoured.
- [x] S6 Limits package. Global cap and bounded per-client rate limiter,
      where a client is an IPv4 address or an IPv6 /64. Tests prove bounded
      memory under many distinct clients and refusal at the rate.
- [x] S7 Certificates package. ECDSA generation with SANs, exact-certificate
      pinning with rotation support, explicit insecure flag, half-a-pair
      detection. Tests prove a real TLS 1.3 handshake succeeds only against
      the pinned certificate and that a certificate without its key is
      rejected.

## Phase 2: Modes

- [x] S8 `sluice forward` and the `app` runner every mode shares: logger,
      process settings, metrics registry, admin listener, readiness, signal
      handling with drain. Plain TCP forwarding on the shared packages, with
      the concurrency cap, timeouts, and metrics. Echo test through the
      forwarder, cap enforced, shutdown drains within the configured timeout.
      Demonstrated by hand.
- [x] S9 `sluice tls receiver` and `sluice tls entry`. An encrypted hop with
      certificate pinning, an auto-generated receiver certificate, a handshake
      deadline, and the shared serving tuning. End-to-end TLS test, wrong
      certificate refused unless insecure is explicit, silent and garbage
      clients dropped. Demonstrated by hand.
- [x] S10 Reverse tunnel wire protocol. Versioned handshake with a digested,
      constant-time token, client-declared bindings, and per-binding results,
      plus the per-stream header. Exhaustive tests: bad token, length-varying
      tokens, oversized and truncated frames at every offset, wrong version,
      duplicate bindings, and the count ceiling checked before any body read.
      This is on the unrecoverable list and gets the deepest tests in the repo.
      The handshake deadline is the caller's (S11) to set on the connection.
- [x] S11 `sluice reverse server` and `sluice reverse client`. TLS, yamux,
      client-declared bindings, reconnect with capped jittered backoff, many
      independent clients. End-to-end tests from a user through a public port
      to a local echo, two bindings reaching the right targets, the client
      surviving a server restart, wrong token and wrong pin refused, and a
      bind failure on one address not sinking the others. Demonstrated by hand
      with the real binary. Session pooling deferred; see the decision above.

## Phase 3: Prove and ship

- [x] S12 Load-test harness and capacity guide. Throughput and setup-rate
      benchmarks (`make bench`) and a `sluice-capacity` tool that measures heap
      per idle connection (`make capacity`), with a guide on sizing a host from
      them. The harness skips rather than fails when the host's ephemeral ports
      or descriptors run out. Published numbers are left to the operator's own
      Linux host, since the splice path and per-host split make any dev-box
      figure misleading; the guide says so plainly.
- [x] S13 Release pipeline. A tag produces linux amd64 and arm64 binaries with a
      checksums file and the version stamped in, via a Makefile `dist` target
      the release workflow calls. Verified locally: both statically-linked ELF
      binaries build and `sluice version` reports the stamped tag.
- [x] S14 Docs and examples. README quick start per mode, example configs for
      all five modes, a templated systemd unit with `LimitNOFILE` and a
      sandbox, and a tuning guide covering descriptors and the kernel settings
      that matter. A test loads and validates every example config so they
      cannot drift from the code.
- [x] S15 Tag v0.1.0.

## Backlog

Agreed out of scope for v0.1.

- Intra-client reverse session pooling: several TLS sessions carrying one
  client's bindings, to spread load across connections and cores and to soften
  yamux head-of-line blocking. Needs a client identity in the handshake.
- Mutual TLS client certificates for the reverse tunnel.
- Per-client tokens with names, for auditing.
- UDP forwarding.
- Windows and macOS builds and verification.
- Config hot reload.
