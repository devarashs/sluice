package reverse

import (
	"bytes"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/devarashs/sluice/internal/config"
)

// slowDownload is a target that sends size bytes over about duration to
// whoever connects, then closes.
func slowDownload(t *testing.T, size int, duration time.Duration) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				const parts = 10
				for range parts {
					if _, err := conn.Write(bytes.Repeat([]byte("d"), size/parts)); err != nil {
						return
					}
					time.Sleep(duration / parts)
				}
			}()
		}
	}()
	return l.Addr().String()
}

func TestReverseClientFinishesTransfersOnShutdown(t *testing.T) {
	const token, size = "reverse-secret", 10 << 20
	dir := t.TempDir()
	server := startServerWith(t, serverConfig(t, dir, token), func(*Server) {})
	public := freeAddr(t)
	deps := newDeps(nil)
	cfg := clientConfig(t, server.Addr().String(), token, filepath.Join(dir, "server.crt"),
		[]ClientBinding{{PublicAddr: public, TargetAddr: slowDownload(t, size, 2*time.Second)}})
	cfg.Listener.DrainTimeout = config.Duration(20 * time.Second)
	stopClient := startClient(t, cfg, deps)
	waitReady(t, deps)

	user, err := net.Dial("tcp", public)
	if err != nil {
		t.Fatal(err)
	}
	defer user.Close()
	user.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(user, make([]byte, size/10)); err != nil {
		t.Fatal(err)
	}

	stopped := make(chan struct{})
	go func() { stopClient(); close(stopped) }()
	time.Sleep(100 * time.Millisecond)

	// The server gives up the address without waiting for another user, so a
	// replacement client can have it, along with others, during the drain.
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		server.bindings.mu.Lock()
		held := len(server.bindings.byPort)
		server.bindings.mu.Unlock()
		if held == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Error("the server still holds the address for a client that is leaving")
			break
		}
	}

	extra := freeAddr(t)
	target := taggedEchoServer(t, "new:")
	newDeps := newDeps(nil)
	defer startClient(t, clientConfig(t, server.Addr().String(), token, filepath.Join(dir, "server.crt"),
		[]ClientBinding{{PublicAddr: public, TargetAddr: target}, {PublicAddr: extra, TargetAddr: target}}), newDeps)()
	waitReady(t, newDeps)
	for _, addr := range []string{public, extra} {
		if got := roundTrip(t, addr, "x"); got != "new:x" {
			t.Errorf("%s answered %q, want the replacement client", addr, got)
		}
	}
	select {
	case <-stopped:
		t.Error("the old client stopped before its transfer was done")
	default:
	}

	rest, err := io.ReadAll(user)
	if err != nil || len(rest) != size-size/10 {
		t.Errorf("read %d of the remaining %d bytes, %v", len(rest), size-size/10, err)
	}
	user.Close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Error("the client did not stop once its last transfer was done")
	}
}

func TestReverseClientDrainIsBounded(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	server := startServerWith(t, serverConfig(t, dir, token), func(*Server) {})
	public := freeAddr(t)
	cfg := clientConfig(t, server.Addr().String(), token, filepath.Join(dir, "server.crt"),
		[]ClientBinding{{PublicAddr: public, TargetAddr: taggedEchoServer(t, "")}})
	deps := newDeps(nil)
	stopClient := startClient(t, cfg, deps)
	waitReady(t, deps)
	user, ok := echoes(t, public, 3*time.Second)
	if !ok {
		t.Fatal("no answer through the tunnel")
	}

	started := time.Now()
	stopClient()
	if took := time.Since(started); took < 250*time.Millisecond || took > 2*time.Second {
		t.Errorf("stopped after %s with a connection open and a drain timeout of 300ms", took)
	}
	user.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := user.Read(make([]byte, 1)); err == nil || isTimeoutErr(err) {
		t.Errorf("err = %v, want the user's connection closed", err)
	}
}
