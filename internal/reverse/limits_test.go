package reverse

import (
	"bytes"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devarashs/sluice/internal/config"
)

// echoes opens a connection to addr, sends a byte, and reports whether the
// tunnel answered within wait. The connection is returned either way.
func echoes(t *testing.T, addr string, wait time.Duration) (net.Conn, bool) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	if _, err := conn.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	return conn, answered(conn, wait)
}

func answered(conn net.Conn, wait time.Duration) bool {
	conn.SetReadDeadline(time.Now().Add(wait))
	_, err := conn.Read(make([]byte, 16))
	return err == nil
}

// startTwoClients connects two clients with two bindings each and returns the
// four public addresses.
func startTwoClients(t *testing.T, server *Server, token, pin string) []string {
	t.Helper()
	var public []string
	for range 2 {
		bindings := []ClientBinding{
			{PublicAddr: freeAddr(t), TargetAddr: taggedEchoServer(t, "")},
			{PublicAddr: freeAddr(t), TargetAddr: taggedEchoServer(t, "")},
		}
		deps := newDeps(nil)
		t.Cleanup(startClient(t, clientConfig(t, server.Addr().String(), token, pin, bindings), deps))
		waitReady(t, deps)
		public = append(public, bindings[0].PublicAddr, bindings[1].PublicAddr)
	}
	return public
}

func TestServerCapHoldsAcrossBindingsAndClients(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	cfg := serverConfig(t, dir, token)
	cfg.Limits.MaxConnections = 3
	server := startServerWith(t, cfg, func(*Server) {})
	public := startTwoClients(t, server, token, filepath.Join(dir, "server.crt"))

	var open []net.Conn
	for _, addr := range public[:3] {
		conn, ok := echoes(t, addr, 3*time.Second)
		if !ok {
			t.Fatalf("%s did not answer below the cap", addr)
		}
		open = append(open, conn)
	}
	// Every address is now at the one shared cap, used or not.
	waiting, ok := echoes(t, public[3], 300*time.Millisecond)
	if ok {
		t.Fatal("a fourth connection was served past a cap of 3")
	}
	if active := server.totalActive(); active != 3 {
		t.Errorf("active = %d, want 3", active)
	}
	// A slot freed on one client's binding serves the other client's user.
	open[0].Close()
	if !answered(waiting, 3*time.Second) {
		t.Fatal("the waiting connection was not served once a slot came free")
	}
}

func TestServerRateHoldsAcrossBindingsAndClients(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	cfg := serverConfig(t, dir, token)
	cfg.Limits.PerClient.ConnectionsPerSecond = 0.001
	cfg.Limits.PerClient.Burst = 2
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	server := startServerWith(t, cfg, func(*Server) {})
	public := startTwoClients(t, server, token, filepath.Join(dir, "server.crt"))

	for i, addr := range public {
		conn, err := net.DialTimeout("tcp", addr, 3*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("x")) // may race with the refusal
		if ok := answered(conn, 3*time.Second); ok != (i < 2) {
			t.Errorf("connection %d served = %v, want only the burst of 2", i, ok)
		}
	}
}

func TestClientCapsTunnelledConnections(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	server := startServerWith(t, serverConfig(t, dir, token), func(*Server) {})
	bindings := []ClientBinding{
		{PublicAddr: freeAddr(t), TargetAddr: taggedEchoServer(t, "")},
		{PublicAddr: freeAddr(t), TargetAddr: taggedEchoServer(t, "")},
	}
	cfg := clientConfig(t, server.Addr().String(), token, filepath.Join(dir, "server.crt"), bindings)
	cfg.Limits.MaxConnections = 2
	deps := newDeps(nil)
	defer startClient(t, cfg, deps)()
	waitReady(t, deps)

	first, ok := echoes(t, bindings[0].PublicAddr, 3*time.Second)
	if !ok {
		t.Fatal("first connection not served")
	}
	if _, ok := echoes(t, bindings[1].PublicAddr, 3*time.Second); !ok {
		t.Fatal("second connection not served")
	}
	refused, ok := echoes(t, bindings[0].PublicAddr, 3*time.Second)
	if ok {
		t.Fatal("a third connection was served past the client's cap of 2")
	}
	refused.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := refused.Read(make([]byte, 1)); err == nil || isTimeoutErr(err) {
		t.Errorf("refused connection: err = %v, want it closed", err)
	}

	// The session survives the refusal and the freed slot is usable.
	first.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := echoes(t, bindings[0].PublicAddr, time.Second); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no connection served after a slot came free")
		}
	}
}

func TestReverseClientWarnsAboutALimitItCannotApply(t *testing.T) {
	dir := t.TempDir()
	server, err := NewServer(serverConfig(t, dir, "t"), newDeps(nil)) // for the certificate
	if err != nil {
		t.Fatal(err)
	}
	server.tunnel.Close()
	cfg := clientConfig(t, "127.0.0.1:1", "t", filepath.Join(dir, "server.crt"),
		[]ClientBinding{{PublicAddr: "127.0.0.1:1", TargetAddr: "127.0.0.1:1"}})
	cfg.Limits.PerClient.ConnectionsPerSecond = 5
	if err := cfg.Validate(); err != nil {
		t.Fatalf("a configuration that used to load no longer does: %v", err)
	}
	var logs bytes.Buffer
	if _, err := NewClient(cfg, newDeps(&logs)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "limits.perClient has no effect") {
		t.Errorf("no warning in %q", logs.String())
	}
}

func TestStreamWindow(t *testing.T) {
	var window config.ByteSize
	if err := validateStreamWindow(&window); err != nil || window != DefaultStreamWindow {
		t.Errorf("default = %s, %v", window, err)
	}
	window = 2 * config.MiB
	if err := validateStreamWindow(&window); err != nil {
		t.Error(err)
	}
	yamuxConfig := sessionConfig(&bytes.Buffer{}, window)
	if yamuxConfig.MaxStreamWindowSize != 2<<20 {
		t.Errorf("session window = %d", yamuxConfig.MaxStreamWindowSize)
	}
	for _, bad := range []config.ByteSize{1, MinStreamWindow - 1, MaxStreamWindow + 1} {
		var fieldErr *config.FieldError
		if err := validateStreamWindow(&bad); !errors.As(err, &fieldErr) || fieldErr.Field != "streamWindow" {
			t.Errorf("%d: err = %v, want FieldError on streamWindow", bad, err)
		}
	}
}
