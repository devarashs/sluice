package forward

import (
	"bufio"
	"io"
	"net"
	"testing"
	"time"

	parser "github.com/pires/go-proxyproto"

	"github.com/devarashs/sluice/internal/metrics"
	"github.com/devarashs/sluice/internal/proxyproto"
)

// target accepts connections and hands them to the test.
func target(t *testing.T) (addr string, accepted <-chan net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	conns := make(chan net.Conn, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conns <- conn
		}
	}()
	return listener.Addr().String(), conns
}

func next(t *testing.T, accepted <-chan net.Conn) net.Conn {
	t.Helper()
	select {
	case conn := <-accepted:
		t.Cleanup(func() { conn.Close() })
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		return conn
	case <-time.After(5 * time.Second):
		t.Fatal("the target got no connection")
		return nil
	}
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	return conn
}

func TestProxyProtocolNamesTheClientBeforeItsBytes(t *testing.T) {
	cases := map[string]struct {
		listen, dialHost string
		family           parser.AddressFamilyAndProtocol
	}{
		"IPv4": {"127.0.0.1:0", "127.0.0.1", parser.TCPv4},
		// A dual-stack listener reports IPv4 clients as ::ffff:127.0.0.1.
		"IPv4 on a dual-stack listener": {":0", "127.0.0.1", parser.TCPv4},
		"IPv6":                          {"[::1]:0", "::1", parser.TCPv6},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if c.family == parser.TCPv6 {
				probe, err := net.Listen("tcp", c.listen)
				if err != nil {
					t.Skipf("no IPv6 loopback here: %v", err)
				}
				probe.Close()
			}
			targetAddr, accepted := target(t)
			cfg := validConfig(t, targetAddr)
			cfg.ListenAddr = c.listen
			cfg.ProxyProtocol = proxyproto.V2
			deps := testDeps()
			addr, _ := start(t, cfg, deps)
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				t.Fatal(err)
			}

			// The header must not wait for the client, or a protocol in which the
			// server speaks first would hang.
			client := dial(t, net.JoinHostPort(c.dialHost, port))
			backend := next(t, accepted)
			reader := bufio.NewReader(backend)
			header, err := parser.Read(reader)
			if err != nil {
				t.Fatal(err)
			}
			if header.TransportProtocol != c.family {
				t.Errorf("family %#x, want %#x", header.TransportProtocol, c.family)
			}
			if got, want := header.SourceAddr.String(), client.LocalAddr().String(); got != want {
				t.Errorf("source %s, want the client's address %s", got, want)
			}
			if got, want := header.DestinationAddr.String(), client.RemoteAddr().String(); got != want {
				t.Errorf("destination %s, want the address the client dialled, %s", got, want)
			}

			if _, err := client.Write([]byte("hello")); err != nil {
				t.Fatal(err)
			}
			client.(*net.TCPConn).CloseWrite()
			if got, err := io.ReadAll(reader); err != nil || string(got) != "hello" {
				t.Fatalf("after the header the target read %q, %v", got, err)
			}
			backend.Close()

			// The header is sluice's own, so it is not in the client's traffic.
			for deadline := time.Now().Add(5 * time.Second); metricValue(t, deps, "sluice_relay_ended_total", metrics.CauseClean) < 1; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the relay did not end")
				}
			}
			if got := metricValue(t, deps, "sluice_relay_bytes_total", metrics.DirectionUpstream); got != 5 {
				t.Errorf("upstream bytes = %v, want the client's 5", got)
			}
		})
	}
}

// TestProxyProtocolIsAheadOfEarlyBytes has the client's bytes waiting in the
// forwarder before the target is even dialled.
func TestProxyProtocolIsAheadOfEarlyBytes(t *testing.T) {
	targetAddr, accepted := target(t)
	cfg := validConfig(t, targetAddr)
	cfg.ProxyProtocol = proxyproto.V2
	addr, _ := start(t, cfg, testDeps())
	for range 50 {
		client := dial(t, addr)
		if _, err := client.Write([]byte("early")); err != nil {
			t.Fatal(err)
		}
		reader := bufio.NewReader(next(t, accepted))
		if _, err := parser.Read(reader); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, 5)
		if _, err := io.ReadFull(reader, got); err != nil || string(got) != "early" {
			t.Fatalf("read %q, %v", got, err)
		}
	}
}

func TestProxyProtocolIsOffByDefault(t *testing.T) {
	targetAddr, accepted := target(t)
	addr, _ := start(t, validConfig(t, targetAddr), testDeps())
	client := dial(t, addr)
	if _, err := client.Write([]byte("plain")); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 5)
	if _, err := io.ReadFull(next(t, accepted), got); err != nil || string(got) != "plain" {
		t.Fatalf("the target's first bytes were %q, %v", got, err)
	}
}

// TestProxyProtocolTargetThatClosesEarly covers a target that hangs up without
// reading the header: that client is let go, and the next one is served.
func TestProxyProtocolTargetThatClosesEarly(t *testing.T) {
	targetAddr, accepted := target(t)
	cfg := validConfig(t, targetAddr)
	cfg.ProxyProtocol = proxyproto.V2
	addr, stop := start(t, cfg, testDeps())
	for range 20 {
		client := dial(t, addr)
		backend := next(t, accepted)
		backend.(*net.TCPConn).SetLinger(0)
		backend.Close()
		if n, err := client.Read(make([]byte, 1)); err == nil {
			t.Fatalf("read %d bytes from a target that sent none", n)
		} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
			t.Fatal("the client was left waiting after the target closed")
		}
	}
	client := dial(t, addr)
	backend := next(t, accepted)
	if _, err := parser.Read(bufio.NewReader(backend)); err != nil {
		t.Fatalf("the next client was not announced: %v", err)
	}
	client.Close()
	backend.Close()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
}

func TestProxyProtocolRejectsUnknownVersion(t *testing.T) {
	cfg := &Config{ListenAddr: ":0", TargetAddr: "10.0.0.1:80", ProxyProtocol: "v1"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("accepted proxyProtocol v1")
	}
}
