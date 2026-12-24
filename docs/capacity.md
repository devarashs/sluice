# Measuring sluice's capacity

sluice is built to hold a large number of connections per host. How many a
given host can actually hold is set by that host: its memory, its CPU, its
kernel settings, and above all whether it is Linux, where the relay's `splice`
fast path holds no user-space buffer at all. So sluice does not publish a
headline number; it ships the harness to measure one where it matters.

This is the method and the tools. Tuning the host first is in
[tuning.md](tuning.md).

## What decides capacity

- **Memory per connection.** The ceiling for idle or low-traffic connections.
  On Linux a forwarded TCP connection is two kernel sockets joined by `splice`
  pipes, so sluice itself holds goroutine stacks and bookkeeping per connection.
  The stacks are a large part of that. On
  platforms without `splice`, and on the TLS and reverse paths, sluice holds a
  pooled buffer per active copy direction (`bufferSize`, 16KiB by default), so
  per-connection memory is higher.
- **File descriptors per connection.** Two for an idle forwarded connection
  on Linux and up to six while it moves data, two through a TLS mode, one at
  each end of a reverse tunnel. This ceiling can be reached before memory; the
  table is in [tuning.md](tuning.md).
- **Throughput per connection.** For connections moving data, the limit is CPU
  and copy efficiency. The `splice` path copies in the kernel; the buffered
  path copies through the pooled buffer.
- **Slow readers through a reverse tunnel.** On top of the pooled buffers, each
  end holds what has arrived through the tunnel until its local socket takes
  it, up to `streamWindow` (1MiB by default) per connection. Normally that is
  little, but users who read slowly can fill it, so the worst case on a reverse
  server is `limits.maxConnections` times `streamWindow`.
- **Connection setup rate.** New connections per second, bounded by the accept
  path, the concurrency cap, and the host's ephemeral-port range and file
  descriptors.

## The harness

Two tools, both checked in.

**Benchmarks** (`make bench`, or `go test -bench=. -benchmem ./internal/bench/`)
measure relay throughput and connection setup rate. They are Go benchmarks, so
a plain `go test` skips them and the merge gate stays fast. The setup-rate
benchmarks lean hard on ephemeral ports; on an untuned host they skip with a
pointer to [tuning.md](tuning.md) rather than fail.

**`sluice-capacity`** (`make capacity CONNS=50000`, or
`go run ./cmd/sluice-capacity -conns 50000`) opens that many concurrent idle
connections through an in-process forwarder and reports the growth in heap,
goroutine stacks, and (on Linux) file descriptors per connection.
It is a development and sizing tool; it is not built into the `sluice` binary
or shipped in releases. Raise `ulimit -n` before a large run: on Linux it needs
four descriptors per connection, two for the forwarder and two for the tool,
and some spare for connections being opened.

## How to size a host

1. Tune the host per [tuning.md](tuning.md): file descriptors and the sysctl
   settings. Capacity measured on an untuned host is the untuned host's limit,
   not sluice's.
2. Run `sluice-capacity` on that host at a realistic connection count for your
   traffic. Divide your memory budget for the relay by the reported
   per-connection memory to get a memory-bound connection ceiling, and the
   open-file limit by the reported descriptors to get a descriptor-bound one for
   idle connections; use six per connection if most are busy at once.
   Leave room in the memory budget for kernel socket memory, which the tool
   does not count.
3. Run `make bench` for throughput and setup rate, and for data-heavy traffic
   size by throughput rather than connection count.
4. Bring the real mode up, drive representative traffic, and watch the admin
   `/metrics` (`sluice_connections_active`, the relay byte counters) and
   process RSS, as in [tuning.md](tuning.md). The live numbers under your own
   traffic are the ones to trust.
5. Set `limits.maxConnections` from the lower of the memory-bound and
   descriptor-bound ceilings, leaving headroom.

## Sample run, and why you should not trust it for sizing

Run on the development machine this was built on — **Windows, loopback, so the
buffered path, not Linux `splice`** — purely to show the shape of the output:

```
BenchmarkRelayThroughput-16    922.70 MB/s    1 B/op    0 allocs/op

sluice-capacity -conns 3000
per connection (heap):    ~39035 bytes
per connection (stacks):  ~32801 bytes
per connection (memory):  ~71836 bytes
```

Read those numbers together with their caveats:

- The ~72KB per connection is the **buffered path on Windows**: two 16KiB
  pooled buffers and bookkeeping on the heap, plus about 32KB of goroutine
  stacks, and both ends of every connection living in one process. On Linux
  the `splice` path holds no buffer, and in a real deployment the two ends are separate hosts, so the per-host
  figure is lower. Measure on your Linux target; do not carry this
  number over.
- The ~920 MB/s is a single loopback connection on a laptop, bounded by that,
  not by sluice. A tuned server with many connections across cores reaches far
  higher aggregate throughput.

The point of the sample is the method and the output format. The numbers that
should drive a sizing decision are the ones you measure on the host you will
deploy to, under traffic that resembles production.
