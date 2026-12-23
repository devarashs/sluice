// Package proxyproto tells a backend which client a relayed connection came
// from, by sending a PROXY protocol version 2 header ahead of the client's
// bytes. The format is section 2.2 of
// https://www.haproxy.org/download/3.0/doc/proxy-protocol.txt.
//
// sluice only sends these headers. It never reads one: whoever sends a header
// chooses the address in it, so believing one is a decision about trust, not
// about parsing.
package proxyproto

import (
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/devarashs/sluice/internal/config"
)

// Version is the `proxyProtocol` setting of a mode that has a target.
type Version string

const (
	// Off sends no header. It is the default, because a backend that does not
	// expect a header takes it for the client's first bytes.
	Off Version = ""
	// V2 sends the binary version 2 header.
	V2 Version = "v2"
)

// Validate rejects a version this package cannot send. field is the JSON path
// of the setting.
func (v Version) Validate(field string) error {
	if v != Off && v != V2 {
		return config.Invalid(field, "must be %q, or left out to send no header; got %q", string(V2), string(v))
	}
	return nil
}

// signature starts every version 2 header.
const signature = "\r\n\r\n\x00\r\nQUIT\n"

// The two bytes after the signature: version 2 with the PROXY command, then the
// address family and transport.
const (
	commandProxy = 0x21
	familyUnspec = 0x00
	familyTCP4   = 0x11
	familyTCP6   = 0x21
)

// Send writes the header for client to target when v asks for one. Call it
// after dialling target and before relaying, so that nothing from the client
// can reach target first. The header goes out in a single write, as the
// protocol requires, and timeout bounds it. The write deadline stays set; the
// relay clears it.
func (v Version) Send(target, client net.Conn, timeout time.Duration) error {
	if v == Off {
		return nil
	}
	if err := target.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return fmt.Errorf("proxy protocol: %w", err)
	}
	if _, err := target.Write(Header(client.RemoteAddr(), client.LocalAddr())); err != nil {
		return fmt.Errorf("proxy protocol: send header: %w", err)
	}
	return nil
}

// Header encodes a version 2 header for a TCP connection from source to
// destination, which is the address the client connected to.
//
// IPv4-mapped IPv6 addresses, which is how a dual-stack listener reports IPv4
// clients, are sent as IPv4. If only one of the two is IPv4 it is sent in its
// mapped form, because a header has a single family. IPv6 zones have no place in
// the format and are dropped. Unless both addresses are TCP addresses, the header
// says the client is unknown instead of guessing.
func Header(source, destination net.Addr) []byte {
	src, srcOK := tcpAddrPort(source)
	dst, dstOK := tcpAddrPort(destination)

	header := append(make([]byte, 0, 16+36), signature...)
	header = append(header, commandProxy)
	if !srcOK || !dstOK {
		return append(header, familyUnspec, 0, 0)
	}
	if src.Addr().Is4() && dst.Addr().Is4() {
		header = append(header, familyTCP4, 0, 12)
		header = append(header, src.Addr().AsSlice()...)
		header = append(header, dst.Addr().AsSlice()...)
	} else {
		srcIP, dstIP := src.Addr().As16(), dst.Addr().As16()
		header = append(header, familyTCP6, 0, 36)
		header = append(header, srcIP[:]...)
		header = append(header, dstIP[:]...)
	}
	header = binary.BigEndian.AppendUint16(header, src.Port())
	return binary.BigEndian.AppendUint16(header, dst.Port())
}

// tcpAddrPort returns addr with an IPv4-mapped address unmapped, and false when
// addr is not a usable TCP address.
func tcpAddrPort(addr net.Addr) (netip.AddrPort, bool) {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok || tcp == nil {
		return netip.AddrPort{}, false
	}
	ip, ok := netip.AddrFromSlice(tcp.IP)
	if !ok {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip.Unmap(), uint16(tcp.Port)), true
}
