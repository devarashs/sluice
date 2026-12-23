# Showing backends the client's address

A backend behind sluice sees every connection coming from sluice's own address.
With `"proxyProtocol": "v2"`, sluice starts each connection to the target with a
[PROXY protocol](https://www.haproxy.org/download/3.0/doc/proxy-protocol.txt)
version 2 header that carries the client's address and port, and the address the
client connected to:

```json
{
  "listenAddr": "0.0.0.0:8080",
  "targetAddr": "10.0.0.5:80",
  "proxyProtocol": "v2"
}
```

It is off by default. Set up the backend first: HAProxy, nginx, Envoy, Postfix
and many others can read the header, but one that does not expect it takes it
for the client's first bytes and fails. Turn it on for both together.

**On the backend, accept the header only from sluice's address.** Whoever can
send a header can claim any client address.

## Which modes send it

| Mode | Client address in the header |
| --- | --- |
| `forward` | the client that connected to `listenAddr` |
| `tls receiver` | the host that connected to the receiver, which is the entry |
| `tls entry`, `reverse server`, `reverse client` | not supported; the setting is refused |

- **`tls receiver`** never learns who connected to the entry. If the entry runs
  on the client's own machine, the header names that machine. If one entry
  serves several machines, they all show up as the entry.
- **`reverse client`** dials the backends, but the tunnel does not tell it who
  the user is. Sending the header would need a change to the tunnel protocol, so
  it is refused rather than sent with the wrong address.

If another proxy or a NAT sits in front of sluice, sluice sees that device's
address and reports it. sluice does not read PROXY headers itself: a header that
arrives from a client is passed on as ordinary data, after sluice's own.

## Details

- The header is sent as soon as the target is connected, before anything from the
  client and without waiting for it, so protocols where the server speaks first
  work.
- IPv4 clients of a dual-stack listener are reported as IPv4.
- If sluice cannot tell the address, the header says so (family `UNSPEC`). A
  backend may refuse such a connection.
- `sluice_relay_bytes_total` counts the client's traffic and leaves the header
  out. It is 28 bytes per connection for IPv4 and 52 for IPv6.
- If the target closes before the header is sent, the connection counts in
  `sluice_dial_failures_total`.
