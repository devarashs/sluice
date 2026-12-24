package proxyproto

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	parser "github.com/pires/go-proxyproto"

	"github.com/devarashs/sluice/internal/config"
)

func tcp(ip string, port int) *net.TCPAddr {
	return &net.TCPAddr{IP: net.ParseIP(ip), Port: port}
}

// TestHeaderMatchesTheSpecification compares whole headers with bytes laid out
// by hand from section 2.2. The specification describes each field and gives
// the signature, but prints no complete version 2 header to copy.
func TestHeaderMatchesTheSpecification(t *testing.T) {
	const (
		start = "\x0D\x0A\x0D\x0A\x00\x0D\x0A\x51\x55\x49\x54\x0A" + // signature
			"\x21" // version 2, command PROXY
		v6Source      = "\x20\x01\x0D\xB8\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01"
		v6Destination = "\x20\x01\x0D\xB8\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02"
		v4Mapped      = "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\xFF\xFF\xC0\x00\x02\x01"
	)
	v4 := start + "\x11\x00\x0C" + // TCP over IPv4, 12 bytes follow
		"\xC0\x00\x02\x01" + "\xC6\x33\x64\x02" + // 192.0.2.1, 198.51.100.2
		"\xC8\x22" + "\x01\xBB" // 51234, 443
	v6 := start + "\x21\x00\x24" + // TCP over IPv6, 36 bytes follow
		v6Source + v6Destination + "\xC8\x22" + "\x01\xBB"
	unknown := start + "\x00\x00\x00"

	fourByte := &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1).To4(), Port: 51234}
	zoned := &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 51234, Zone: "eth0"}
	cases := map[string]struct {
		source, destination net.Addr
		want                string
	}{
		"IPv4":                         {fourByte, tcp("198.51.100.2", 443), v4},
		"IPv4-mapped sent as IPv4":     {tcp("::ffff:192.0.2.1", 51234), tcp("::ffff:198.51.100.2", 443), v4},
		"IPv6":                         {tcp("2001:db8::1", 51234), tcp("2001:db8::2", 443), v6},
		"IPv6 zone dropped":            {zoned, tcp("2001:db8::2", 443), v6},
		"IPv4 to IPv6 sent as mapped":  {fourByte, tcp("2001:db8::2", 443), start + "\x21\x00\x24" + v4Mapped + v6Destination + "\xC8\x22" + "\x01\xBB"},
		"no source":                    {nil, tcp("198.51.100.2", 443), unknown},
		"no destination":               {fourByte, nil, unknown},
		"nil TCP address":              {(*net.TCPAddr)(nil), tcp("198.51.100.2", 443), unknown},
		"TCP address without an IP":    {&net.TCPAddr{Port: 1}, tcp("198.51.100.2", 443), unknown},
		"address of another transport": {&net.UnixAddr{Name: "/run/x", Net: "unix"}, tcp("198.51.100.2", 443), unknown},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if got := Header(c.source, c.destination); string(got) != c.want {
				t.Errorf("header\n got %x\nwant %x", got, c.want)
			}
		})
	}
}

// FuzzHeader checks the encoder against a parser written by someone else: what
// it reads back must be the addresses that went in, and it must stop exactly
// where the client's bytes begin.
func FuzzHeader(f *testing.F) {
	v4, v6 := []byte{192, 0, 2, 1}, []byte(net.ParseIP("2001:db8::1"))
	f.Add(v4, uint16(1), v4, uint16(65535), []byte("GET / HTTP/1.1\r\n"))
	f.Add(v6, uint16(0), v6, uint16(443), []byte(signature))
	f.Add([]byte(net.IPv4(192, 0, 2, 1)), uint16(80), v6, uint16(443), []byte{})
	f.Add([]byte{}, uint16(80), v4, uint16(443), []byte("x"))
	f.Add([]byte{1, 2, 3}, uint16(80), v4, uint16(443), []byte("x"))

	f.Fuzz(func(t *testing.T, srcIP []byte, srcPort uint16, dstIP []byte, dstPort uint16, payload []byte) {
		source := &net.TCPAddr{IP: srcIP, Port: int(srcPort)}
		destination := &net.TCPAddr{IP: dstIP, Port: int(dstPort)}
		header := Header(source, destination)
		reader := bufio.NewReader(io.MultiReader(bytes.NewReader(header), bytes.NewReader(payload)))
		parsed, err := parser.Read(reader)

		src, srcOK := netip.AddrFromSlice(srcIP)
		dst, dstOK := netip.AddrFromSlice(dstIP)
		if !srcOK || !dstOK {
			// The protocol lets a receiver refuse an unknown client, and this
			// parser does.
			if len(header) != 16 || !errors.Is(err, parser.ErrUnsupportedAddressFamilyAndProtocol) {
				t.Fatalf("header %x for an unknown client: %v", header, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("header %x: %v", header, err)
		}
		if parsed.Version != 2 || parsed.Command != parser.PROXY {
			t.Fatalf("parsed version %d, command %v", parsed.Version, parsed.Command)
		}
		wantFamily := parser.TCPv6
		if src.Unmap().Is4() && dst.Unmap().Is4() {
			wantFamily = parser.TCPv4
		}
		if parsed.TransportProtocol != wantFamily {
			t.Fatalf("family %#x, want %#x", parsed.TransportProtocol, wantFamily)
		}
		gotSrc, gotDst, ok := parsed.TCPAddrs()
		if !ok || !gotSrc.IP.Equal(source.IP) || !gotDst.IP.Equal(destination.IP) || gotSrc.Port != source.Port || gotDst.Port != destination.Port {
			t.Fatalf("parsed %v to %v, want %v to %v", gotSrc, gotDst, source, destination)
		}
		if rest, err := io.ReadAll(reader); err != nil || !bytes.Equal(rest, payload) {
			t.Fatalf("after the header: %q, %v; want %q", rest, err, payload)
		}
	})
}

func TestValidate(t *testing.T) {
	for _, v := range []Version{Off, V2} {
		if err := v.Validate("proxyProtocol"); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	for _, v := range []Version{"v1", "V2", "true"} {
		var fieldErr *config.FieldError
		if err := v.Validate("proxyProtocol"); !errors.As(err, &fieldErr) || fieldErr.Field != "proxyProtocol" {
			t.Errorf("%q: err = %v, want a FieldError for proxyProtocol", v, err)
		}
	}
}

func TestSendOffWritesNothing(t *testing.T) {
	// A closed connection would fail any write.
	near, far := net.Pipe()
	near.Close()
	far.Close()
	if err := Off.Send(near, far, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := V2.Send(near, far, time.Second); err == nil {
		t.Fatal("sending to a closed connection reported no error")
	}
}
