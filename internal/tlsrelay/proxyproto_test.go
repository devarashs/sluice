package tlsrelay

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"

	parser "github.com/pires/go-proxyproto"

	"github.com/devarashs/sluice/internal/metrics"
	"github.com/devarashs/sluice/internal/proxyproto"
)

// TestReceiverNamesThePeerThatConnected checks the header carries the address
// that opened the encrypted connection, arrives in the clear ahead of the
// decrypted bytes, and stays out of the byte counts.
func TestReceiverNamesThePeerThatConnected(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	cfg := receiverConfig(t, t.TempDir(), listener.Addr().String())
	cfg.ProxyProtocol = proxyproto.V2
	deps := newDeps(nil)
	receiver, err := NewReceiver(cfg, deps)
	if err != nil {
		t.Fatal(err)
	}
	addr, _ := run(t, receiver)

	peer, err := tls.Dial("tcp", addr, &tls.Config{InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if _, err := peer.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}

	backend, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer backend.Close()
	backend.SetDeadline(time.Now().Add(5 * time.Second))
	reader := bufio.NewReader(backend)
	header, err := parser.Read(reader)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := header.SourceAddr.String(), peer.LocalAddr().String(); got != want {
		t.Errorf("source %s, want %s", got, want)
	}
	if got := header.DestinationAddr.String(); got != addr {
		t.Errorf("destination %s, want the receiver's address %s", got, addr)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(reader, got); err != nil || string(got) != "hello" {
		t.Fatalf("after the header the target read %q, %v", got, err)
	}
	waitFor(t, "the client's bytes to be counted", func() bool {
		return metricValue(t, deps, "sluice_relay_bytes_total", metrics.DirectionUpstream) == 5
	})
}
