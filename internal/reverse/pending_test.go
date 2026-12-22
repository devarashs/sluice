package reverse

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devarashs/sluice/internal/config"
	"github.com/devarashs/sluice/internal/listen"
)

// addrConn is a connection that only has a remote address and can be closed.
type addrConn struct {
	net.Conn
	remote net.Addr
	closed atomic.Bool
}

func (c *addrConn) RemoteAddr() net.Addr { return c.remote }
func (c *addrConn) Close() error         { c.closed.Store(true); return nil }

func connFrom(ip string) *addrConn {
	return &addrConn{remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 1}}
}

func TestPendingSetMakesRoomFromTheBusiestSource(t *testing.T) {
	p := newPendingSet(4)
	quiet := connFrom("192.0.2.1")
	quietEntry, _ := p.add(quiet) // the oldest, but alone at its source
	var busy []*addrConn
	for range 20 {
		c := connFrom("198.51.100.7")
		busy = append(busy, c)
		p.add(c)
	}
	if quiet.closed.Load() {
		t.Error("one busy source displaced another source's only connection")
	}
	for i, c := range busy {
		if want := i < len(busy)-3; c.closed.Load() != want {
			t.Errorf("busy connection %d closed = %v, want %v", i, c.closed.Load(), want)
		}
	}
	if len(p.entries) != 4 {
		t.Errorf("%d entries, want the maximum of 4", len(p.entries))
	}
	if !p.remove(quietEntry) || p.remove(quietEntry) {
		t.Error("remove should succeed once")
	}
}

func TestPendingSetTreatsAnIPv6NetworkAsOneSource(t *testing.T) {
	p := newPendingSet(2)
	quiet := connFrom("192.0.2.1")
	p.add(quiet)
	for _, ip := range []string{"2001:db8::1", "2001:db8::2", "2001:db8::3"} {
		p.add(connFrom(ip))
	}
	if quiet.closed.Load() {
		t.Error("addresses from one /64 were counted as separate sources")
	}
}

func TestSilentPeersDoNotKeepAClientOut(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	cfg := serverConfig(t, dir, token)
	cfg.MaxClients = 2
	cfg.MaxPendingClients = 4
	cfg.HandshakeTimeout = config.Duration(time.Minute)
	server := startServerWith(t, cfg, func(*Server) {})
	for range 12 {
		conn, err := net.Dial("tcp", server.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}

	public := freeAddr(t)
	deps := newDeps(nil)
	stop := startClient(t, clientConfig(t, server.Addr().String(), token, filepath.Join(dir, "server.crt"),
		[]ClientBinding{{PublicAddr: public, TargetAddr: taggedEchoServer(t, "T:")}}), deps)
	defer stop()
	waitReady(t, deps)
	if got := roundTrip(t, public, "x"); got != "T:x" {
		t.Fatalf("got %q", got)
	}
	// The established session is no longer pending, so more silent peers cannot
	// displace it.
	for range 12 {
		conn, err := net.Dial("tcp", server.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	if got := roundTrip(t, public, "y"); got != "T:y" {
		t.Fatalf("got %q", got)
	}
}

func TestClientBeyondMaxClientsIsToldSo(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	cfg := serverConfig(t, dir, token)
	cfg.MaxClients = 1
	server := startServerWith(t, cfg, func(*Server) {})
	pin := filepath.Join(dir, "server.crt")
	deps := newDeps(nil)
	stop := startClient(t, clientConfig(t, server.Addr().String(), token, pin,
		[]ClientBinding{{PublicAddr: freeAddr(t), TargetAddr: "127.0.0.1:1"}}), deps)
	defer stop()
	waitReady(t, deps)

	second, err := NewClient(clientConfig(t, server.Addr().String(), token, pin,
		[]ClientBinding{{PublicAddr: freeAddr(t), TargetAddr: "127.0.0.1:1"}}), newDeps(nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := second.connectAndServe(context.Background()); err == nil || !strings.Contains(err.Error(), "server error") {
		t.Fatalf("err = %v, want a server error status", err)
	}
}

func TestTunnelPortIsRateLimitedPerClient(t *testing.T) {
	dir := t.TempDir()
	cfg := serverConfig(t, dir, "t")
	cfg.TunnelPerClient.ConnectionsPerSecond = 0.001
	cfg.TunnelPerClient.Burst = 3
	server := startServerWith(t, cfg, func(*Server) {})
	for i := range 5 {
		conn, err := net.Dial("tcp", server.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, err = conn.Read(make([]byte, 1))
		if closed := !isTimeoutErr(err); closed != (i >= 3) {
			t.Errorf("connection %d: closed = %v (%v), want only those past the burst closed", i, closed, err)
		}
	}
}

// brokenListener fails every Accept with the same error.
type brokenListener struct {
	net.Listener
	err     error
	accepts atomic.Int64
}

func (l *brokenListener) Accept() (net.Conn, error) {
	l.accepts.Add(1)
	return nil, l.err
}

func TestAcceptErrorsDoNotSpin(t *testing.T) {
	var logs bytes.Buffer
	server, err := NewServer(serverConfig(t, t.TempDir(), "t"), newDeps(&logs))
	if err != nil {
		t.Fatal(err)
	}
	broken := &brokenListener{Listener: server.tunnel, err: errors.New("too many open files")}
	server.tunnel = broken
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := server.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if n := broken.accepts.Load(); n < 2 || n > 20 {
		t.Errorf("Accept was called %d times in 300ms, want a handful", n)
	}
	if n := strings.Count(logs.String(), "accept failed"); n != 1 {
		t.Errorf("logged %d times, want once a second", n)
	}
}

// stallingConn is a peer that stops reading once stalled is set: writes then
// block until their deadline or until the connection is closed.
type stallingConn struct {
	net.Conn
	stalled  atomic.Bool
	closed   chan struct{}
	once     sync.Once
	mu       sync.Mutex
	deadline time.Time
}

func (c *stallingConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return c.Conn.SetDeadline(t)
}

func (c *stallingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func (c *stallingConn) Write(p []byte) (int, error) {
	if !c.stalled.Load() {
		return c.Conn.Write(p)
	}
	c.mu.Lock()
	deadline := c.deadline
	c.mu.Unlock()
	var expired <-chan time.Time
	if !deadline.IsZero() {
		expired = time.After(time.Until(deadline))
	}
	select {
	case <-expired:
		return 0, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

type oneConnListener struct {
	net.Listener
	conns chan net.Conn
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	conn, ok := <-l.conns
	if !ok {
		return nil, net.ErrClosed
	}
	return conn, nil
}

func (l *oneConnListener) Close() error { close(l.conns); return l.Listener.Close() }

func TestClientThatStopsReadingLosesItsSlot(t *testing.T) {
	const token = "reverse-secret"
	cfg := serverConfig(t, t.TempDir(), token)
	cfg.HandshakeTimeout = config.Duration(500 * time.Millisecond)
	real, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fake := &oneConnListener{Listener: real, conns: make(chan net.Conn, 1)}
	var stalling *stallingConn
	reached := make(chan struct{})
	server := startServerWith(t, cfg, func(s *Server) {
		s.tunnel.Close()
		s.tunnel = fake
		open := s.openPublic
		s.openPublic = func(addr string) (*listen.Listener, error) {
			stalling.stalled.Store(true)
			close(reached)
			return open(addr)
		}
	})

	raw, err := net.Dial("tcp", real.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	accepted, err := real.Accept()
	if err != nil {
		t.Fatal(err)
	}
	stalling = &stallingConn{Conn: accepted, closed: make(chan struct{})}
	fake.conns <- stalling

	conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
	if err := WriteClientHello(conn, token, []Binding{{PublicAddr: "127.0.0.1:0"}}); err != nil {
		t.Fatal(err)
	}
	<-reached
	if server.clientCap.Held() != 1 {
		t.Fatal("the authenticated client should hold a slot")
	}
	deadline := time.Now().Add(3 * time.Second)
	for server.clientCap.Held() != 0 {
		if time.Now().After(deadline) {
			stalling.Close() // let the server stop
			t.Fatal("a client that stopped reading still holds its slot")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTunnelLimitDefaultsAndValidation(t *testing.T) {
	cfg := serverConfig(t, t.TempDir(), "t")
	if cfg.MaxPendingClients != DefaultMaxPendingClients || cfg.TunnelPerClient.ConnectionsPerSecond != DefaultTunnelRate ||
		cfg.TunnelPerClient.Burst != DefaultMaxClients || cfg.TunnelPerClient.MaxTrackedClients == 0 {
		t.Errorf("defaults not applied: %+v", cfg)
	}
	for field, mutate := range map[string]func(*ServerConfig){
		"maxPendingClients":     func(c *ServerConfig) { c.MaxPendingClients = -1 },
		"tunnelPerClient.burst": func(c *ServerConfig) { c.TunnelPerClient.Burst = -1 },
	} {
		cfg := serverConfig(t, t.TempDir(), "t")
		mutate(cfg)
		var fieldErr *config.FieldError
		if err := cfg.Validate(); !errors.As(err, &fieldErr) || fieldErr.Field != field {
			t.Errorf("err = %v, want FieldError on %s", err, field)
		}
	}
}
