# sluice

A gated channel for TCP traffic. One Go binary that moves connections between
hosts three ways:

- **`sluice forward`** moves traffic from a local port to a remote address.
- **`sluice tls entry` / `sluice tls receiver`** form an encrypted hop between
  two hosts, with certificate pinning.
- **`sluice reverse server` / `sluice reverse client`** expose services behind
  NAT or a firewall through a public host, over TLS, multiplexed.

Built for production use at high connection counts. The primary target is
Ubuntu and Debian on x86_64; arm64 binaries are cross-compiled.

Every mode shares one configuration vocabulary, structured logging, a
Prometheus and pprof admin endpoint, a global connection cap and a bounded
per-client rate limit, and a graceful drain on shutdown.

## Install

Download a binary for your platform from the
[releases page](https://github.com/devarashs/sluice/releases) and verify it
against the published `checksums.txt`:

```bash
sha256sum -c checksums.txt --ignore-missing
chmod +x sluice-linux-amd64
sudo install sluice-linux-amd64 /usr/local/bin/sluice
sluice version
```

Or build from source with Go 1.27 or newer:

```bash
git clone https://github.com/devarashs/sluice.git
cd sluice
make build        # produces ./bin/sluice
```

Every mode reads a JSON config: `sluice <mode> -config path.json`. Example
configs for all of them are in [`examples/`](examples). Run any command with
`-h` for its flags, or `sluice help` for the list of modes.

## `sluice forward`

A plain TCP forwarder. Everything arriving on `listenAddr` is dialled through
to `targetAddr`. On Linux this is two kernel sockets joined by `splice`, with
no user-space copy.

```json
{
  "listenAddr": "0.0.0.0:8080",
  "targetAddr": "10.0.0.5:80",
  "limits": { "maxConnections": 150000, "perClient": { "connectionsPerSecond": 50 } },
  "admin": { "listenAddr": "127.0.0.1:9800" }
}
```

```bash
sluice forward -config forward.json
```

## `sluice tls` — an encrypted hop

Two hosts: the **receiver** runs next to the target and terminates TLS; the
**entry** runs next to the clients and originates it. Trust is a pin, not a
certificate authority. The receiver owns a certificate, generates one on first
start if it has none, and the entry holds a copy of that exact certificate and
accepts nothing else. There is no hostname check and no expiry to forget.

On the receiver (the target side):

```json
{
  "listenAddr": "0.0.0.0:9443",
  "targetAddr": "127.0.0.1:10002",
  "certFile": "/etc/sluice/receiver.crt",
  "keyFile": "/etc/sluice/receiver.key"
}
```

```bash
sluice tls receiver -config receiver.json
# On first start it logs the certificate's fingerprint and writes receiver.crt.
```

Copy `receiver.crt` to the entry host, then on the entry (the client side):

```json
{
  "listenAddr": "127.0.0.1:8080",
  "receiverAddr": "203.0.113.10:9443",
  "pinnedCertFile": "/etc/sluice/receiver.crt"
}
```

```bash
sluice tls entry -config entry.json
```

Clients connect to the entry's `listenAddr` in the clear; the traffic crosses
the network encrypted and emerges at the receiver's `targetAddr`.

To connect without a pin during testing, set `"insecureSkipVerify": true` on
the entry instead of `pinnedCertFile`. It is logged loudly and leaves the hop
open to interception; do not use it in production.

## `sluice reverse` — reach a service behind NAT

The **server** runs on a public host. The **client** runs beside the private
services and dials out to the server, so nothing needs to be reachable at the
client. The client tells the server which public ports to open and where each
one leads locally; the server carries every user connection back over one
multiplexed, pinned TLS session.

On the public server:

```json
{
  "tunnelListenAddr": "0.0.0.0:9000",
  "token": "a-long-random-shared-secret",
  "certFile": "/etc/sluice/reverse-server.crt",
  "keyFile": "/etc/sluice/reverse-server.key"
}
```

```bash
sluice reverse server -config reverse-server.json
# Logs the certificate fingerprint and writes reverse-server.crt on first start.
```

Copy `reverse-server.crt` to the client host, then beside the private services:

```json
{
  "serverAddr": "203.0.113.20:9000",
  "token": "a-long-random-shared-secret",
  "pinnedCertFile": "/etc/sluice/reverse-server.crt",
  "bindings": [
    { "publicAddr": "0.0.0.0:8080", "targetAddr": "127.0.0.1:3000" },
    { "publicAddr": "0.0.0.0:8443", "targetAddr": "127.0.0.1:8443" }
  ]
}
```

```bash
sluice reverse client -config reverse-client.json
```

A user reaching `203.0.113.20:8080` is served by the client's local
`127.0.0.1:3000`, and `:8443` by `127.0.0.1:8443`. The token must match on both
ends. The client reconnects on its own with backoff if the server restarts.
Many independent clients can share one server, each with its own public ports.

A public address belongs to one client session at a time. A client asking for
an address that another connected client holds is refused that binding, and a
wildcard such as `0.0.0.0:8080` counts as every address on its port. When a
client reconnects after its network dropped, the server checks whether the old
session still answers and, if it stays silent for five seconds, closes it and
hands the address over. A client should therefore keep `dialTimeout` above five
seconds (the default is ten); with less it still recovers, after a few retries.

`limits.maxConnections` on the server is one cap for all user connections, over
every binding of every client together, and `limits.perClient` counts a user's
new connections across all public ports. (Up to v0.1.0 each binding had its own
cap and its own rate, so a value chosen per port may need raising.) At the cap,
further users wait in the kernel's accept queue. The cap is shared, not divided:
the users of one busy client can fill it and leave other clients' users waiting,
so leave headroom, or run separate servers for clients that must not affect each
other. Both are off unless set, and
the server warns at startup when there is no cap. On the client,
`limits.maxConnections` caps the tunnelled connections it handles, closing any
beyond it; v0.1.0 ignored it. `limits.perClient` has no effect there and logs
a warning.

`streamWindow` (default `"1MiB"`, from `"256KiB"` to `"64MiB"`), on either end,
is how much one tunnelled connection may have in flight towards that end. A
connection's throughput cannot exceed the window divided by the round-trip
time, and a slow reader can make that end hold up to a full window in memory,
so budget for `maxConnections` times `streamWindow` in the worst case.

A connection keeps its TCP behaviour through the tunnel: either side can end its
half and still receive the rest, and a connection that breaks off is reset at
the other end rather than closed as if it were complete. This needs the server
and the client both newer than v0.1.0, which closes the whole connection as soon
as one side is done. The reset follows the failure by one second, so a
very slow reader can lose the end of a reply that the target had completed before
it reset.

Two optional server settings bound what the tunnel port spends on peers that
have not presented the token yet; `maxClients` counts only clients that have.

| Key | Default | What |
| --- | --- | --- |
| `maxPendingClients` | `256`, or `maxClients` if larger | connections still authenticating; when reached, the oldest from the busiest address is closed to admit a new one |
| `tunnelPerClient` | a tenth of `maxClients` per second, at least 10; burst of `maxClients`, or the rate if larger | rate limit on new tunnel connections per client address, with the same fields as `limits.perClient`; always on |

Both go by the source address of the connection. Behind a TCP load balancer or
proxy every client has the balancer's address, so they all share one allowance
and a misbehaving peer uses up everyone's. The defaults leave room for
`maxClients` clients at one address; limit abusive sources at the balancer. The
same applies to `limits.perClient` when the public ports are balanced.

## Operating sluice

**Admin endpoints.** Every mode serves, on `admin.listenAddr` (default
`127.0.0.1:9800`, loopback unless you change it):

| Path | What |
| --- | --- |
| `/healthz` | liveness, always `ok` while the process runs |
| `/readyz` | readiness; `503` until the mode is accepting, and again from the moment shutdown starts |
| `/metrics` | Prometheus metrics, all prefixed `sluice_` |
| `/debug/pprof/` | Go profiles |

Binding the admin listener beyond loopback exposes pprof and traffic figures to
the network, and sluice logs a warning when you do.

**Shutdown.** One `SIGINT` or `SIGTERM` starts a graceful drain: the mode stops
accepting, lets connections in flight finish for `listener.drainTimeout`, then
closes the rest. `/readyz` reports `503` from the start, and the admin endpoints
answer until the drain is over. A second signal exits at once.

Behind a load balancer, set the top-level `shutdownDelay` (default `"0s"`) a
little above the time it takes to notice a failing `/readyz`. Sluice then goes
on accepting for that long before the drain begins, so no new connection is
refused. Keep the delay, the drain timeout and a few seconds to spare within the
service manager's stop timeout (`TimeoutStopSec` in systemd).

A reverse client tells its server that it is leaving and finishes the
connections it has. The server releases the public ports at once, so a
replacement client can take them while the old one still drains. Users who
connect at that very moment can be cut off, more than one on a busy port. A
v0.1.0 server does not release the ports: until the client has drained, it
accepts every new user only to close the connection.

Start a replacement after the old client has begun to stop, not before. A port
that is refused because another client holds it is not asked for again until the
client reconnects.

**Configuration.** Durations are strings with a unit (`"30s"`, `"10m"`); sizes
are strings with a unit (`"64KiB"`) or a plain byte count. Unknown or misspelled
fields are rejected at load with the line and field named, so a typo can never
silently disable a limit. See the files in [`examples/`](examples) for every
field.

**Client addresses.** Backends see sluice's address unless `forward` or
`tls receiver` is set to send a PROXY protocol header. How to turn it on, and
which address each mode can report, is in
[`docs/proxy-protocol.md`](docs/proxy-protocol.md).

**Deployment.** A templated systemd unit is in
[`examples/sluice@.service`](examples/sluice@.service); setting it up, running
several instances, and moving from the v0.1.0 unit are in
[`docs/systemd.md`](docs/systemd.md). Under the unit, give `certFile` and
`keyFile` as plain file names: services cannot write to `/etc/sluice`. Tuning
for high connection counts — file-descriptor limits and the kernel settings that matter
— is in [`docs/tuning.md`](docs/tuning.md).

**Capacity.** How many connections a host can hold depends on the host, so
sluice ships the harness to measure it rather than a headline number:
`make bench` for throughput and setup rate, `make capacity` for memory
and descriptors per connection. The method and how to size from it are in
[`docs/capacity.md`](docs/capacity.md).

## Status

Pre-release. Progress and the design decisions behind it are tracked in
[ROADMAP.md](ROADMAP.md).

## Licence

MIT. See [LICENSE](LICENSE).
