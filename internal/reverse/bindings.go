package reverse

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/devarashs/sluice/internal/listen"
)

// The operating system does not keep public addresses exclusive for us. On
// Linux every listener here is bound with SO_REUSEPORT, so a second bind of
// the same address by this process succeeds and the kernel splits users
// between the two; elsewhere a wildcard and a specific address on one port can
// coexist. The registry below is therefore what guarantees that one public
// address belongs to one client session, on every platform.
//
// The other half is giving an address back. A client that loses its network
// without a FIN reconnects while its old session still looks open, and the
// protocol carries no client identity that would prove the two are the same.
// So a claim is never handed over on request: the session holding it is asked
// to prove it is alive, and only one that stays silent is closed.

// livenessTimeout is how long the holder of a contested address has to show
// any sign of life before it is taken for dead. It is well under the default
// dialTimeout, so a reconnecting client normally recovers on its first try.
const livenessTimeout = 5 * time.Second

// bindBudgetProbes bounds, in units of the liveness timeout, how long one
// hello may spend waiting on the holders of the addresses it wants.
const bindBudgetProbes = 4

var (
	errAddressTaken      = errors.New("reverse: address is in use by another client")
	errAddressRepeated   = errors.New("reverse: address repeats another binding of this client")
	errBindingsAbandoned = errors.New("reverse: gave up waiting for the address to be released")
)

// tenant is one client session as the registry sees it: the owner of every
// public address it claimed.
type tenant struct {
	client string
	conn   *trackedConn

	// released is closed when the tenant's listeners are closed and its
	// addresses are free again.
	released    chan struct{}
	releaseOnce sync.Once

	mu      sync.Mutex
	session *yamux.Session // nil until the handshake has finished

	// alive caches the holders this tenant has already seen answer, so many
	// contested bindings cost one probe. Only its own handshake uses it.
	alive map[*tenant]struct{}
}

func newTenant(client string, conn *trackedConn) *tenant {
	return &tenant{client: client, conn: conn, released: make(chan struct{}), alive: make(map[*tenant]struct{})}
}

func (t *tenant) setSession(session *yamux.Session) {
	t.mu.Lock()
	t.session = session
	t.mu.Unlock()
}

// dead asks the tenant's peer for a sign of life and reports whether none came
// within timeout. An answer to the ping counts, and so does any byte received
// meanwhile, because on a saturated link the answer may queue behind data. A
// tenant still in its handshake is not dead: deadlines bound that phase.
func (t *tenant) dead(ctx context.Context, timeout time.Duration) bool {
	t.mu.Lock()
	session := t.session
	t.mu.Unlock()
	if session == nil {
		return false
	}

	before := t.conn.received.Load()
	answered := make(chan error, 1)
	go func() {
		_, err := session.Ping()
		answered <- err
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-answered:
		// An error means the session has ended, or could not even send.
		return err != nil
	case <-t.released:
		return true
	case <-ctx.Done():
		return false
	case <-timer.C:
		return t.conn.received.Load() == before
	}
}

// evict ends the tenant's session. The raw connection goes first so that
// nothing waits on writing a goodbye to a peer that is not there.
func (t *tenant) evict() {
	t.conn.Close()
	t.mu.Lock()
	session := t.session
	t.mu.Unlock()
	if session != nil {
		session.Close()
	}
}

// trackedConn counts the bytes received from the peer, which is the evidence
// dead relies on.
type trackedConn struct {
	net.Conn
	received atomic.Uint64
}

func (c *trackedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.received.Add(uint64(n))
	return n, err
}

// registry records which tenant owns each public address.
type registry struct {
	mu     sync.Mutex
	byPort map[uint16][]claim
}

type claim struct {
	addr   netip.Addr
	tenant *tenant
}

func newRegistry() *registry {
	return &registry{byPort: make(map[uint16][]claim)}
}

// claim records addr as t's and returns nil, or returns the tenant already
// holding an address that overlaps it, which may be t itself.
//
// A client may overlap its own wildcard with a more specific address, since
// both lead to it and the kernel prefers the specific one. Across clients any
// overlap is a conflict, or one could divert part of another's traffic.
func (r *registry) claim(addr netip.AddrPort, t *tenant) *tenant {
	r.mu.Lock()
	defer r.mu.Unlock()
	if holder := r.holderLocked(addr, t); holder != nil {
		return holder
	}
	r.byPort[addr.Port()] = append(r.byPort[addr.Port()], claim{addr: addr.Addr(), tenant: t})
	return nil
}

// holder is the tenant that stands in the way of t claiming addr, if any.
func (r *registry) holder(addr netip.AddrPort, t *tenant) *tenant {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holderLocked(addr, t)
}

func (r *registry) holderLocked(addr netip.AddrPort, t *tenant) *tenant {
	for _, held := range r.byPort[addr.Port()] {
		same := held.addr == addr.Addr()
		overlaps := same || held.addr.IsUnspecified() || addr.Addr().IsUnspecified()
		if same || (overlaps && held.tenant != t) {
			return held.tenant
		}
	}
	return nil
}

// drop gives back a single address, for a claim whose bind then failed.
func (r *registry) drop(addr netip.AddrPort, t *tenant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.removeLocked(addr.Port(), func(c claim) bool { return c.tenant == t && c.addr == addr.Addr() })
}

// release gives back everything t holds. Its listeners must already be closed.
func (r *registry) release(t *tenant) {
	r.mu.Lock()
	for port := range r.byPort {
		r.removeLocked(port, func(c claim) bool { return c.tenant == t })
	}
	r.mu.Unlock()
	t.releaseOnce.Do(func() { close(t.released) })
}

func (r *registry) removeLocked(port uint16, remove func(claim) bool) {
	var kept []claim
	for _, c := range r.byPort[port] {
		if !remove(c) {
			kept = append(kept, c)
		}
	}
	if len(kept) == 0 {
		delete(r.byPort, port)
		return
	}
	r.byPort[port] = kept
}

// canonicalAddr reduces the spellings of one address to a single key: an
// IPv4-mapped address is its IPv4 address, a zone is ignored, and every
// wildcard is the same one, because Go binds them all dual-stack.
func canonicalAddr(addr *net.TCPAddr) netip.AddrPort {
	ip := addr.AddrPort().Addr().Unmap().WithZone("")
	if !ip.IsValid() || ip.IsUnspecified() {
		ip = netip.IPv6Unspecified()
	}
	return netip.AddrPortFrom(ip, uint16(addr.Port))
}

// bind claims publicAddr for t and opens it.
func (s *Server) bind(ctx context.Context, publicAddr string, t *tenant) (*listen.Listener, error) {
	// Resolve once, so the address claimed is the address bound.
	resolved, err := net.ResolveTCPAddr("tcp", publicAddr)
	if err != nil {
		return nil, fmt.Errorf("reverse: %w", err)
	}
	key := canonicalAddr(resolved)
	if key.Port() != 0 {
		if err := s.claim(ctx, key, t); err != nil {
			return nil, err
		}
	}

	listener, err := s.openPublic(resolved.String())
	if err != nil {
		if key.Port() != 0 {
			s.bindings.drop(key, t)
		}
		return nil, err
	}
	if key.Port() == 0 {
		// The kernel picked a port that was free; record which one.
		if bound, ok := listener.Addr().(*net.TCPAddr); ok && s.bindings.claim(canonicalAddr(bound), t) != nil {
			listener.Close()
			return nil, errAddressTaken
		}
	}
	return listener, nil
}

// claim takes addr for t, first closing any session that holds it but no
// longer answers.
func (s *Server) claim(ctx context.Context, addr netip.AddrPort, t *tenant) error {
	for {
		holder := s.bindings.claim(addr, t)
		if holder == nil {
			return nil
		}
		if holder == t {
			return errAddressRepeated
		}
		if err := s.evictIfDead(ctx, holder, t, addr); err != nil {
			return err
		}
	}
}

// evictIfDead closes holder's session if its peer no longer answers and waits
// for its addresses to come free. An error means holder keeps them.
func (s *Server) evictIfDead(ctx context.Context, holder, t *tenant, addr netip.AddrPort) error {
	if _, alive := t.alive[holder]; alive {
		return errAddressTaken
	}
	if !holder.dead(ctx, s.livenessTimeout) {
		t.alive[holder] = struct{}{}
		return errAddressTaken
	}
	s.deps.Logger.Warn("closing a client session that stopped answering; another client wants its address",
		"client", holder.client, "newClient", t.client, "address", addr.String())
	holder.evict()
	select {
	case <-holder.released:
		return nil
	case <-ctx.Done():
		return errBindingsAbandoned
	}
}
