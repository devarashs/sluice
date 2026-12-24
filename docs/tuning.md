# Tuning sluice for high connection counts

sluice is written to hold a large number of concurrent connections per host,
but the process can only use headroom the kernel gives it. The defaults on a
stock Ubuntu or Debian box are set for interactive use, not for a relay holding
hundreds of thousands of sockets. This is what to raise and why.

The figure to keep in mind is how many **file descriptors one connection costs**
in each process on Linux:

| Mode | Descriptors per connection | What they are |
| --- | --- | --- |
| `forward`, idle | 2 | client socket and target socket |
| `forward`, moving data both ways | 6 | the same, and a `splice` pipe (two ends) per direction |
| `tls entry`, `tls receiver` | 2 | one socket on each side |
| `reverse server`, `reverse client` | 1 | the user or target socket; the tunnel itself is one shared socket |

The pipes are what keep forwarded bytes out of user space. A connection holds
one only while bytes are moving in that direction, or waiting for a slow reader.
So a host with 500,000 mostly idle forwarded connections needs a bit over
1,000,000 descriptors, and up to 3,000,000 if all of them were busy both ways at
once. After a burst Go keeps spare pipes for a few minutes before it closes
them. A test (`internal/cli/descriptors_linux_test.go`) counts the idle figures
in running processes on every change.

## File descriptors

The open-file limit is the hard ceiling on concurrency. sluice reads it at
startup, logs it, and warns when it is below 65536. It does not raise it
itself: since Go 1.19 the runtime already lifts the soft limit to the hard
limit, so what is left is raising the *hard* limit, which only the operator
can do.

Under systemd, set it on the unit — the shipped
[`sluice@.service`](../examples/sluice@.service) already carries:

```ini
LimitNOFILE=1048576
```

Keep it above `limits.maxConnections` times the figure in the table: 1048576 is
enough for about 170,000 forwarded connections that are all busy, or 500,000
that are idle or go through a TLS mode.

A cap sized for idle connections, such as 500,000, does not fit if they all
become busy. Past the limit, connections that are already open keep working,
because a relay that cannot get a pipe copies through a buffer instead, but new
connections fail until descriptors are free again.

Not holding a pipe while idle costs a few system calls each time a connection
wakes up. That is about 8% on small request-and-reply traffic within one host,
and it matters less the longer the network round trip is.

To go higher, raise `fs.nr_open` first (below; the kernel default is 1048576
and no process limit can exceed it), then `LimitNOFILE` with
`systemctl edit sluice@<name>`. Outside systemd, raise it for the service user in `/etc/security/limits.d/sluice.conf`:

```
sluice   soft   nofile   1048576
sluice   hard   nofile   1048576
```

and confirm at runtime with `cat /proc/$(pidof sluice)/limits | grep 'open files'`.

## Kernel settings

These go in `/etc/sysctl.d/99-sluice.conf` and apply with `sysctl --system`.
Treat them as starting points and confirm against your traffic; the right
values depend on connection lifetime and rate.

```ini
# Accept backlog. sluice holds excess clients here while it waits for a
# concurrency slot, so a small backlog drops connections under a burst.
net.core.somaxconn = 65535
net.ipv4.tcp_max_syn_backlog = 65535

# System-wide file handles, above the per-process LimitNOFILE so the box as a
# whole does not run out first. fs.nr_open is the ceiling for that per-process
# limit. systemd may already have raised both: check with
# `sysctl fs.file-max fs.nr_open`, and leave out any line whose current value is
# higher, or it lowers the limit.
fs.file-max = 4194304
fs.nr_open = 4194304

# Local source ports for the connections sluice dials outward (forward
# targets, tls receivers, reverse local targets). Without a wide range a busy
# forwarder exhausts ephemeral ports before it exhausts anything else.
net.ipv4.ip_local_port_range = 1024 65535

# Reclaim closed connections sooner so TIME_WAIT does not pin ephemeral ports
# on a host that opens and closes many short connections.
net.ipv4.tcp_tw_reuse = 1
net.ipv4.tcp_fin_timeout = 15

# Larger connection-tracking table if a stateful firewall (nftables/iptables)
# is in the path; an undersized table drops connections with
# "nf_conntrack: table full". Omit if conntrack is disabled.
net.netfilter.nf_conntrack_max = 2097152

# Socket memory. Raise the ceilings so many connections can each hold a
# reasonable buffer; the kernel autotunes within these bounds.
net.core.rmem_max = 16777216
net.core.wmem_max = 16777216
net.ipv4.tcp_rmem = 4096 87380 16777216
net.ipv4.tcp_wmem = 4096 65536 16777216

# Pipe buffers for `sluice forward`. Go asks for 1MiB per splice pipe, but once
# one user's pipes pass this many pages (16384, or 64MiB, by default) the kernel
# gives that user's new pipes a much smaller buffer, which means more system
# calls for bulk transfers. 0 removes the limit. It bounds what a local user
# can pin in kernel memory, so change it only on a dedicated host, and measure
# whether it helps your traffic.
# fs.pipe-user-pages-soft = 0
```

## sluice's own knobs

- **`limits.maxConnections`** caps concurrency for the whole process: a reverse
  server applies it over every binding of every client together. Set it from the
  descriptor budget and the memory budget, not higher than the host can hold.
- **`limits.perClient`** rate-limits new connections per client address (an
  IPv4 address or an IPv6 /64), with bounded memory. It slows a source down but
  does not limit how many connections that source holds: one that keeps its
  connections open can still fill the cap over time. A reverse server counts a
  user across all public ports. Set `connectionsPerSecond` and `burst` to your
  real client behaviour.
- **`process.memoryLimit`** hands the Go runtime a soft heap ceiling; as the
  heap approaches it the collector works harder rather than letting the kernel
  OOM-kill the process. Pair it with `process.gcPercent` if you want fewer
  collections between the current heap and that ceiling.
- **`listener.acceptors`** is the number of accept loops per address; it
  defaults to the CPU count on Linux, where each acceptor has its own
  `SO_REUSEPORT` socket so accepting scales across cores.
- **`bufferSize`** is the per-direction relay buffer for connections that
  cannot use the kernel `splice` path (the TLS and reverse modes). Larger
  buffers raise throughput per connection at the cost of memory per
  connection; the 16KiB default matches a TLS record.

## Measuring on your host

Bring the mode up, drive representative traffic, and watch:

- `sluice_connections_active` and `sluice_connections_accepted_total` on the
  admin `/metrics` for the load actually reached.
- `sluice_relay_bytes_total` for traffic. `forward` and the `tls` modes count
  bytes as they move; the `reverse` modes add them when a connection ends.
- Resident memory (`/proc/<pid>/status` `VmRSS`) divided by
  `sluice_connections_active` for the per-connection cost, which is what turns
  a memory budget into a connection ceiling.
- `go_goroutines` and the GC pause metrics for runtime pressure.
- `process_open_fds` against `process_max_fds` on `/metrics`, and `ss -s`, for
  headroom before the ceilings above.
