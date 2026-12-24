package reverse

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devarashs/sluice/internal/app"
	"github.com/devarashs/sluice/internal/config"
	"github.com/devarashs/sluice/internal/listen"
)

// lockedBuffer collects logs that may be read while they are written.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logTo returns deps whose log goes to b, at debug level.
func logTo(b *lockedBuffer) app.Deps {
	deps := newDeps(nil)
	deps.Logger = slog.New(slog.NewTextHandler(b, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return deps
}

// TestOverlappingReconnectsGetEveryAddress lets a client lose its network and
// come back while the server still holds the old session. A dialTimeout below
// the liveness timeout makes it give up on attempts that are still waiting, so
// several of its attempts are in progress at once. The timeouts leave room for a
// handshake on a busy machine: a client whose dialTimeout is shorter than its
// handshake cannot connect at all, whatever the server does.
func TestOverlappingReconnectsGetEveryAddress(t *testing.T) {
	const token = "reverse-secret"
	for name, c := range map[string]struct{ liveness, dial time.Duration }{
		"dialTimeout below the liveness timeout": {2500 * time.Millisecond, time.Second},
		"dialTimeout just above it":              {time.Second, 1200 * time.Millisecond},
		"dialTimeout well above it":              {300 * time.Millisecond, 5 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var clientLogs, serverLogs lockedBuffer
			t.Cleanup(func() {
				if t.Failed() {
					t.Logf("client:\n%s\nserver:\n%s", clientLogs.String(), serverLogs.String())
				}
			})
			server := startServerWith(t, serverConfig(t, dir, token), func(s *Server) {
				s.livenessTimeout = c.liveness
				s.deps.Logger = logTo(&serverLogs).Logger
			})
			pin := filepath.Join(dir, "server.crt")
			target := taggedEchoServer(t, "T:")
			var bindings []ClientBinding
			for range 16 {
				bindings = append(bindings, ClientBinding{PublicAddr: freeAddr(t), TargetAddr: target})
			}

			proxy := newFreezableProxy(t, server.Addr().String())
			staleDeps := newDeps(nil)
			defer startClient(t, clientConfig(t, proxy.addr, token, pin, bindings), staleDeps)()
			waitReady(t, staleDeps)
			proxy.frozen.Store(true)

			cfg := clientConfig(t, server.Addr().String(), token, pin, bindings)
			cfg.DialTimeout = config.Duration(c.dial)
			deps := logTo(&clientLogs)
			stop := startClient(t, cfg, deps)
			waitReady(t, deps)
			for _, b := range bindings {
				if got := roundTrip(t, b.PublicAddr, "x"); got != "T:x" {
					t.Errorf("%s answered %q", b.PublicAddr, got)
				}
			}
			stop()
			if c.dial < c.liveness && !strings.Contains(clientLogs.String(), "session ended; reconnecting") {
				t.Error("the client never gave up on an attempt, so no attempts overlapped")
			}
			if n := strings.Count(clientLogs.String(), "binding refused"); n != 0 {
				t.Errorf("%d bindings were refused to the only client that wants them", n)
			}
		})
	}
}

func wantsFor(t *testing.T, addrs ...string) []*want {
	t.Helper()
	bindings := make([]Binding, len(addrs))
	for i, a := range addrs {
		bindings[i].PublicAddr = a
	}
	return resolveAll(context.Background(), bindings)
}

func TestClaimAllIsAllOrNothingWhileAHolderIsUnsettled(t *testing.T) {
	r := newRegistry()
	first, second := newTenant("first", nil), newTenant("second", nil)
	if unsettled := r.claimAll(wantsFor(t, "127.0.0.1:80", "127.0.0.1:81"), first, nil); unsettled != nil {
		t.Fatal("an empty registry had holders")
	}

	wants := wantsFor(t, "127.0.0.1:79", "127.0.0.1:80", "0.0.0.0:81")
	if unsettled := r.claimAll(wants, second, nil); !slices.Equal(unsettled, []*tenant{first}) {
		t.Fatalf("unsettled = %v, want the first client once", unsettled)
	}
	if len(r.byPort[79]) != 0 {
		t.Error("the free address was taken although others were still contested")
	}

	// Once the holder is known to be alive the rest can be had.
	if unsettled := r.claimAll(wants, second, map[*tenant]struct{}{first: {}}); unsettled != nil {
		t.Fatal("a holder known to be alive is still unsettled")
	}
	if wants[0].err != nil || wants[1].err != errAddressTaken || wants[2].err != errAddressTaken {
		t.Errorf("results = %v, %v, %v", wants[0].err, wants[1].err, wants[2].err)
	}
}

func TestClaimWaitsForAHolderStillInItsHandshake(t *testing.T) {
	server := &Server{bindings: newRegistry(), livenessTimeout: time.Second, deps: newDeps(nil)}
	holder, waiter := newTenant("holder", nil), newTenant("waiter", nil)
	server.bindings.claimAll(wantsFor(t, "127.0.0.1:80"), holder, nil)

	short, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := server.claimAll(short, wantsFor(t, "127.0.0.1:80", "127.0.0.1:81"), waiter); err == nil {
		t.Fatal("claimed an address whose holder is still in its handshake")
	}
	if len(server.bindings.byPort[81]) != 0 {
		t.Error("an attempt that gave up kept an address")
	}

	time.AfterFunc(50*time.Millisecond, func() { server.bindings.release(holder) })
	wants := wantsFor(t, "127.0.0.1:80", "127.0.0.1:81")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.claimAll(ctx, wants, waiter); err != nil || wants[0].err != nil || wants[1].err != nil {
		t.Fatalf("after the holder left: %v, %v, %v", err, wants[0].err, wants[1].err)
	}
}

// sendHello completes TLS and sends a hello, without waiting for the reply.
func sendHello(raw net.Conn, token string, bindings ...Binding) (*tls.Conn, error) {
	conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS13})
	return conn, WriteClientHello(conn, token, bindings)
}

func waitHeld(t *testing.T, server *Server, want int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); server.clientCap.Held() != want; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d session slots held, want %d", server.clientCap.Held(), want)
		}
	}
}

func TestAttemptEndsWhenItsClientLeaves(t *testing.T) {
	const token = "reverse-secret"
	server := startServerWith(t, serverConfig(t, t.TempDir(), token), func(*Server) {})
	// Something in its handshake holds the address for as long as the test runs.
	server.bindings.claimAll(wantsFor(t, "127.0.0.1:80"), newTenant("holder", nil), nil)

	raw, err := net.Dial("tcp", server.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	conn, err := sendHello(raw, token, Binding{PublicAddr: "127.0.0.1:80"})
	if err != nil {
		t.Fatal(err)
	}
	waitHeld(t, server, 1)
	conn.Close()
	waitHeld(t, server, 0)
}

func TestWatchedConnectionKeepsEarlyBytes(t *testing.T) {
	near, far := net.Pipe()
	defer near.Close()
	c := &trackedConn{Conn: near}
	var gone atomic.Bool
	stop := c.watchPeer(func() { gone.Store(true) })
	far.Write([]byte("early"))
	stop()
	if gone.Load() {
		t.Error("the peer was reported gone while connected")
	}
	go func() { far.Write([]byte(" late")); far.Close() }()
	if got, err := io.ReadAll(c); err != nil || string(got) != "early late" {
		t.Errorf("read %q, %v", got, err)
	}
}

func TestShutdownDoesNotWaitForAHandshake(t *testing.T) {
	const token = "reverse-secret"
	for name, advance := range map[string]func(net.Conn) error{
		"silent from the start": func(net.Conn) error { return nil },
		"silent after TLS": func(raw net.Conn) error {
			return tls.Client(raw, &tls.Config{InsecureSkipVerify: true}).Handshake()
		},
		"waiting for an address": func(raw net.Conn) error {
			_, err := sendHello(raw, token, Binding{PublicAddr: "127.0.0.1:80"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := serverConfig(t, t.TempDir(), token)
			cfg.HandshakeTimeout = config.Duration(time.Minute)
			server, stop := startServer(t, cfg, newDeps(nil))
			server.bindings.claimAll(wantsFor(t, "127.0.0.1:80"), newTenant("holder", nil), nil)
			raw, err := net.Dial("tcp", server.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if err := advance(raw); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond) // let the server get there too
			started := time.Now()
			stop()
			if took := time.Since(started); took > 2*time.Second {
				t.Errorf("shutdown took %s", took)
			}
		})
	}
}

// TestEveryClientCanReconnectAtOnce connects maxClients clients from one
// address, none of which speaks before all are connected.
func TestEveryClientCanReconnectAtOnce(t *testing.T) {
	const token, clients = "reverse-secret", 300
	cfg := serverConfig(t, t.TempDir(), token)
	cfg.MaxClients = clients
	cfg.Listener.Acceptors = 1
	cfg.MaxPendingClients, cfg.TunnelPerClient.ConnectionsPerSecond, cfg.TunnelPerClient.Burst = 0, 0, 0
	cfg.HandshakeTimeout = config.Duration(time.Minute)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	server := startServerWith(t, cfg, func(*Server) {})

	conns := make([]net.Conn, clients)
	for i := range conns {
		// The system refuses connections while the accept queue is full, which
		// says nothing about the server's own limits.
		conn, err := net.Dial("tcp", server.Addr().String())
		for deadline := time.Now().Add(20 * time.Second); err != nil && time.Now().Before(deadline); {
			time.Sleep(20 * time.Millisecond)
			conn, err = net.Dial("tcp", server.Addr().String())
		}
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		conn.(*net.TCPConn).SetLinger(0) // so repeated runs do not use up local ports
		conn.SetDeadline(time.Now().Add(time.Minute))
		conns[i] = conn
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for _, raw := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, err := sendHello(raw, token, Binding{PublicAddr: "127.0.0.1:0"})
			if err != nil {
				return
			}
			if hello, err := ReadServerHello(conn, 1); err == nil && hello.Status == StatusAccepted && hello.Results[0].OK {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != clients {
		t.Errorf("%d of %d clients got a session", accepted.Load(), clients)
	}
}

func TestTunnelLimitsFollowMaxClients(t *testing.T) {
	for _, c := range []struct {
		maxClients int
		rate       float64
		wantRate   float64
		wantBurst  int
		wantMax    int
	}{
		{0, 0, 12.8, 128, 256},
		{10, 0, 10, 10, 256},
		{1000, 0, 100, 1000, 1000},
		{0, 20, 20, 128, 256},
		{0, 500, 500, 500, 256},
	} {
		cfg := serverConfig(t, t.TempDir(), "t")
		cfg.MaxClients, cfg.MaxPendingClients = c.maxClients, 0
		cfg.TunnelPerClient.ConnectionsPerSecond, cfg.TunnelPerClient.Burst = c.rate, 0
		if err := cfg.Validate(); err != nil {
			t.Fatal(err)
		}
		if got := cfg.TunnelPerClient; got.ConnectionsPerSecond != c.wantRate || got.Burst != c.wantBurst || cfg.MaxPendingClients != c.wantMax {
			t.Errorf("maxClients %d, rate %v: got rate %v, burst %d, pending %d; want %v, %d, %d", c.maxClients, c.rate,
				got.ConnectionsPerSecond, got.Burst, cfg.MaxPendingClients, c.wantRate, c.wantBurst, c.wantMax)
		}
	}
}

func TestPortZeroIsRecordedAndRespectsClaims(t *testing.T) {
	server, err := NewServer(serverConfig(t, t.TempDir(), "t"), newDeps(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer server.tunnel.Close()
	first, second := newTenant("first", nil), newTenant("second", nil)

	l, err := bindOne(t, server, "127.0.0.1:0", first)
	if err != nil {
		t.Fatal(err)
	}
	chosen := l.Addr().String()
	l.Close()
	if err := server.bindings.claim(canonical(t, chosen), second); err != errAddressTaken {
		t.Errorf("the port the kernel chose was not recorded: err = %v", err)
	}

	// The kernel hands out a port that another client has claimed but not yet
	// bound: the claim wins.
	reserved := freeAddr(t)
	if err := server.bindings.claim(canonical(t, reserved), first); err != nil {
		t.Fatal(err)
	}
	server.openPublic = func(string) (*listen.Listener, error) { return server.cfg.Listen(reserved, server.deps.Logger) }
	if _, err := bindOne(t, server, "127.0.0.1:0", second); err != errAddressTaken {
		t.Fatalf("err = %v, want the port refused", err)
	}
	free, err := net.Listen("tcp", reserved)
	if err != nil {
		t.Fatalf("the refused listener was left open: %v", err)
	}
	free.Close()
}

func TestResolveStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := resolve(ctx, "name.invalid:80"); err == nil {
		t.Error("resolved a name with a context that had ended")
	}
	for in, want := range map[string]string{":80": ":80", "0.0.0.0:80": "0.0.0.0:80", "[::1]:80": "[::1]:80"} {
		if got, err := resolve(ctx, in); err != nil || got.String() != want {
			t.Errorf("resolve(%q) = %v, %v", in, got, err)
		}
	}
}
