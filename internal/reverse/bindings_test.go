package reverse

import (
	"context"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devarashs/sluice/internal/listen"
)

func canonical(t *testing.T, addr string) netip.AddrPort {
	t.Helper()
	resolved, err := net.ResolveTCPAddr("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	return canonicalAddr(resolved)
}

func TestRegistryConflicts(t *testing.T) {
	cases := []struct {
		held, wanted        string
		otherTenantRefused  bool
		sameTenantIsRefused bool
	}{
		{"127.0.0.1:80", "127.0.0.1:80", true, true},
		{"127.0.0.1:80", "127.0.0.1:81", false, false},
		{"127.0.0.1:80", "127.0.0.2:80", false, false},
		{"127.0.0.1:80", "[::ffff:127.0.0.1]:80", true, true},
		{"0.0.0.0:80", ":80", true, true},
		{"0.0.0.0:80", "[::]:80", true, true},
		{"0.0.0.0:80", "127.0.0.1:80", true, false},
		{"127.0.0.1:80", ":80", true, false},
		{"[::]:80", "127.0.0.1:80", true, false},
		{"[::1]:80", "127.0.0.1:80", false, false},
	}
	for _, c := range cases {
		t.Run(c.held+" then "+c.wanted, func(t *testing.T) {
			r := newRegistry()
			first, second := newTenant("first", nil), newTenant("second", nil)
			held, wanted := canonical(t, c.held), canonical(t, c.wanted)
			if holder := r.claim(held, first); holder != nil {
				t.Fatal("an empty registry refused a claim")
			}
			if refused := r.claim(wanted, second) != nil; refused != c.otherTenantRefused {
				t.Errorf("another client refused = %v, want %v", refused, c.otherTenantRefused)
			}
			r.release(second)
			if refused := r.claim(wanted, first) != nil; refused != c.sameTenantIsRefused {
				t.Errorf("same client refused = %v, want %v", refused, c.sameTenantIsRefused)
			}
			r.release(first)
			if holder := r.claim(wanted, second); holder != nil {
				t.Error("address still held after its owner released it")
			}
		})
	}
}

func TestRegistryGivesAContestedAddressToExactlyOneClient(t *testing.T) {
	r := newRegistry()
	addr := canonical(t, "127.0.0.1:80")
	var winners atomic.Int32
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r.claim(addr, newTenant("racer", nil)) == nil {
				winners.Add(1)
			}
		}()
	}
	wg.Wait()
	if winners.Load() != 1 {
		t.Fatalf("%d clients won the address, want 1", winners.Load())
	}
}

// shareAddresses makes the server's listeners behave the way SO_REUSEPORT does
// on Linux, where binding an address that is already bound succeeds, so the
// server's own exclusivity is what is under test on every platform.
func shareAddresses(s *Server) {
	s.openPublic = func(addr string) (*listen.Listener, error) {
		l, err := s.cfg.Listen(addr, s.deps.Logger)
		if err != nil {
			return s.cfg.Listen("127.0.0.1:0", s.deps.Logger)
		}
		return l, nil
	}
}

// startServerWith is startServer with a chance to adjust the server before it
// accepts anyone.
func startServerWith(t *testing.T, cfg *ServerConfig, adjust func(*Server)) *Server {
	t.Helper()
	server, err := NewServer(cfg, newDeps(nil))
	if err != nil {
		t.Fatal(err)
	}
	adjust(server)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { server.Serve(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server Serve did not return")
		}
	})
	return server
}

func TestSecondClientIsRefusedAnAddressInUse(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	server := startServerWith(t, serverConfig(t, dir, token), shareAddresses)
	pin := filepath.Join(dir, "server.crt")
	public := freeAddr(t)

	firstDeps := newDeps(nil)
	stopFirst := startClient(t, clientConfig(t, server.Addr().String(), token, pin,
		[]ClientBinding{{PublicAddr: public, TargetAddr: taggedEchoServer(t, "first:")}}), firstDeps)
	defer stopFirst()
	waitReady(t, firstDeps)
	waitDialable(t, public)

	second, err := NewClient(clientConfig(t, server.Addr().String(), token, pin,
		[]ClientBinding{{PublicAddr: public, TargetAddr: taggedEchoServer(t, "second:")}}), newDeps(nil))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := second.connectAndServe(ctx); err == nil || !strings.Contains(err.Error(), "none of the requested addresses") {
		t.Fatalf("second client: err = %v, want its only binding refused", err)
	}
	// The healthy first client was asked whether it is alive, and kept its port.
	if got := roundTrip(t, public, "x"); got != "first:x" {
		t.Fatalf("after the refusal the address answered %q, want first:x", got)
	}
}

// freezableProxy relays one hop until frozen, after which it moves nothing and
// closes nothing: to each end the other has vanished without a FIN.
type freezableProxy struct {
	addr   string
	frozen atomic.Bool
}

func newFreezableProxy(t *testing.T, target string) *freezableProxy {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	p := &freezableProxy{addr: l.Addr().String()}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	pump := func(dst, src net.Conn) {
		buf := make([]byte, 32*1024)
		for {
			n, err := src.Read(buf)
			if p.frozen.Load() {
				<-stop
			}
			if n > 0 {
				dst.Write(buf[:n])
			}
			if err != nil {
				dst.Close()
				return
			}
		}
	}
	go func() {
		for {
			in, err := l.Accept()
			if err != nil {
				return
			}
			out, err := net.Dial("tcp", target)
			if err != nil {
				in.Close()
				continue
			}
			t.Cleanup(func() { in.Close(); out.Close() })
			go pump(out, in)
			go pump(in, out)
		}
	}()
	return p
}

func TestReconnectRecoversTheAddressOfADeadSession(t *testing.T) {
	const token = "reverse-secret"
	dir := t.TempDir()
	cfg := serverConfig(t, dir, token)
	cfg.MaxClients = 1 // the dead session holds the only slot as well
	server := startServerWith(t, cfg, func(s *Server) {
		s.livenessTimeout = 300 * time.Millisecond
	})
	pin := filepath.Join(dir, "server.crt")
	bindings := []ClientBinding{
		{PublicAddr: freeAddr(t), TargetAddr: taggedEchoServer(t, "T:")},
		{PublicAddr: freeAddr(t), TargetAddr: taggedEchoServer(t, "T:")},
	}

	proxy := newFreezableProxy(t, server.Addr().String())
	staleDeps := newDeps(nil)
	stopStale := startClient(t, clientConfig(t, proxy.addr, token, pin, bindings), staleDeps)
	defer stopStale()
	waitReady(t, staleDeps)
	waitDialable(t, bindings[0].PublicAddr)

	// A user is connected when the client's network goes away.
	user, err := net.Dial("tcp", bindings[0].PublicAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer user.Close()
	if _, err := user.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	user.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := user.Read(make([]byte, 16)); err != nil {
		t.Fatal(err)
	}
	proxy.frozen.Store(true)

	// The same client comes back over a working path while the server still
	// believes in the old session; keepalive would take most of a minute.
	freshDeps := newDeps(nil)
	stopFresh := startClient(t, clientConfig(t, server.Addr().String(), token, pin, bindings), freshDeps)
	defer stopFresh()
	waitReady(t, freshDeps)
	for _, b := range bindings {
		if got := roundTrip(t, b.PublicAddr, "back"); got != "T:back" {
			t.Fatalf("%s answered %q after the reconnect, want T:back", b.PublicAddr, got)
		}
	}
	// The user stranded on the dead session is let go rather than left hanging.
	user.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := user.Read(make([]byte, 16)); err == nil || isTimeoutErr(err) {
		t.Errorf("stranded user: err = %v, want its connection closed", err)
	}
}

// bindOne claims and opens a single address the way a hello naming it would.
func bindOne(t *testing.T, s *Server, addr string, self *tenant) (*listen.Listener, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	bindings := []Binding{{PublicAddr: addr}}
	wants := resolveAll(ctx, bindings)
	if err := s.claimAll(ctx, wants, self); err != nil {
		t.Fatal(err)
	}
	if wants[0].err != nil {
		return nil, wants[0].err
	}
	return s.open(wants[0], self)
}

func TestAddressIsFreedWhenItsBindFails(t *testing.T) {
	dir := t.TempDir()
	server, err := NewServer(serverConfig(t, dir, "t"), newDeps(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer server.tunnel.Close()
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := occupied.Addr().String()
	if _, err := bindOne(t, server, addr, newTenant("a", nil)); err == nil {
		t.Fatal("bound an address another program holds")
	}
	occupied.Close()
	l, err := bindOne(t, server, addr, newTenant("b", nil))
	if err != nil {
		t.Fatalf("address stayed claimed after its bind failed: %v", err)
	}
	l.Close()
}

func isTimeoutErr(err error) bool {
	netErr, ok := err.(net.Error)
	return ok && netErr.Timeout()
}
