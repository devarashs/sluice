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

It is off by default. The backend has to expect the header: HAProxy, nginx, Envoy,
Postfix and many others can, but one that does not takes it for the client's
first bytes and fails.

## Turning it on and off safely

Whoever sends the header chooses the client address in it, and a backend that
expects one believes the first it gets. sluice relays a client's bytes unchanged,
so if the backend expects a header and sluice is not sending one, a client can
send its own and be believed, because it arrives from sluice's address. So:

- **Accept the header only from sluice's address**, on a port used for nothing
  else.
- **Let nothing else at sluice's address relay to that port:** no other sluice
  instance without `proxyProtocol`, in any mode, and no other proxy.
- **Let clients reach the port only while both sides are on.**

For a new service, configure both sides before you start sluice.

To turn it on for a live service:

1. Open a second port on the backend that expects the header and accepts
   connections only from sluice's address. Leave the current port as it is.
2. In sluice's config, change `targetAddr` to the new port and add
   `"proxyProtocol": "v2"`, both in the same edit. Restart sluice.
3. Check that the backend logs real client addresses, then close the old port.

To turn it off:

1. Open a port on the backend that does not expect the header.
2. In sluice's config, change `targetAddr` to that port and remove
   `proxyProtocol`, both in the same edit. Restart sluice.
3. Close the port that expects the header.

If the backend can only have one port, stop sluice first, change both sides, and
start it again. Changing either side while clients can connect leaves them
failing or, worse, able to choose their own address.

## Which modes send it

| Mode | Client address in the header |
| --- | --- |
| `forward` | the client that connected to `listenAddr` |
| `tls receiver` | whatever host connected to the receiver, usually an entry |
| `tls entry`, `reverse server`, `reverse client` | not supported; the setting is refused |

- **`tls receiver`** reports the host at the other end of its TLS connection. When
  that is an entry, the receiver does not learn who connected to the entry: if one
  entry serves several machines, they all show up as the entry. The receiver does
  not check who connects, so any other TLS client that can reach it is relayed too
  and is reported by its own address.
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
