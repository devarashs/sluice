//go:build linux

package reverse

import (
	"context"
	"net"
	"path/filepath"
	"testing"
	"time"
)

// TestExclusiveAddressWithReusePort covers the real thing: on Linux the kernel
// itself accepts a second bind of the same address, or of a wildcard over it,
// and would split users between the two clients.
func TestExclusiveAddressWithReusePort(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	server, stopServer := startServer(t, serverConfig(t, dir, token), newDeps(nil))
	defer stopServer()
	pin := filepath.Join(dir, "server.crt")
	public := freeAddr(t)
	_, port, err := net.SplitHostPort(public)
	if err != nil {
		t.Fatal(err)
	}

	// Without the server's own bookkeeping the kernel would allow this.
	a, err := server.cfg.Listen(public, server.deps.Logger)
	if err != nil {
		t.Fatal(err)
	}
	b, err := server.cfg.Listen(public, server.deps.Logger)
	a.Close()
	if err != nil {
		t.Fatalf("SO_REUSEPORT did not let the address be shared, so this test proves nothing: %v", err)
	}
	b.Close()

	firstDeps := newDeps(nil)
	stopFirst := startClient(t, clientConfig(t, server.Addr().String(), token, pin,
		[]ClientBinding{{PublicAddr: public, TargetAddr: taggedEchoServer(t, "first:")}}), firstDeps)
	defer stopFirst()
	waitReady(t, firstDeps)
	waitDialable(t, public)

	for _, wanted := range []string{public, "0.0.0.0:" + port, "[::]:" + port} {
		second, err := NewClient(clientConfig(t, server.Addr().String(), token, pin,
			[]ClientBinding{{PublicAddr: wanted, TargetAddr: taggedEchoServer(t, "second:")}}), newDeps(nil))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = second.connectAndServe(ctx)
		cancel()
		if err == nil {
			t.Fatalf("a second client was given %s while %s was in use", wanted, public)
		}
	}
	for range 50 {
		if got := roundTrip(t, public, "x"); got != "first:x" {
			t.Fatalf("a user reached %q, want first:x", got)
		}
	}
}
