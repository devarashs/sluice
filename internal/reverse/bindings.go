package reverse

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strconv"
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
//
// A client may also give up on a slow attempt and start another, so several
// attempts by one client can overlap. An attempt takes all its addresses in
// one step, and only once nobody whose fate is still open holds any of them.
// Two attempts therefore never end up with a share each, and since a waiting
// attempt holds nothing, they cannot wait for each other either.

// livenessTimeout is how long the holder of a contested address has to show
// any sign of life before it is taken for dead. It is well under the default
// dialTimeout, so a reconnecting client normally recovers on its first try.
const livenessTimeout = 5 * time.Second

var (
	errAddressTaken    = errors.New("reverse: address is in use by another client")
	errAddressRepeated = errors.New("reverse: address repeats another binding of this client")
)

// tenant is one client session as the registry sees it: the owner of every
// public address it claimed.
type tenant struct {
	client string
	conn   *trackedConn

	// established is closed once session is set, and released once the
	// tenant's listeners are closed and its addresses are free again. A tenant
	// that has claimed anything reaches one of them within its deadlines.
	established chan struct{}
	released    chan struct{}
	releaseOnce sync.Once

	mu      sync.Mutex
	session *yamux.Session
	probe   *probe // the liveness check in progress, if any
}

// probe is one liveness check, shared by everyone waiting for its outcome.
type probe struct {
	done  chan struct{}
	alive bool // valid once done is closed
}

func newTenant(client string, conn *trackedConn) *tenant {
	return &tenant{client: client, conn: conn, established: make(chan struct{}), released: make(chan struct{})}
}

func (t *tenant) establish(session *yamux.Session) {
	t.mu.Lock()
	t.session = session
	t.mu.Unlock()
	close(t.established)
}

// check starts a liveness check of an established tenant, or joins the one in
// progress. A tenant found dead is closed. The check runs to its end even if
// whoever asked has gone: a client that gives up sooner than timeout would
// otherwise start it over with every attempt and never get its address back.
func (t *tenant) check(timeout time.Duration, logger *slog.Logger) *probe {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.probe != nil {
		return t.probe
	}
	p := &probe{done: make(chan struct{})}
	t.probe = p
	session := t.session
	go func() {
		p.alive = t.answers(session, timeout)
		if !p.alive {
			logger.Warn("closing a client session that stopped answering; its address is wanted", "client", t.client)
			// The raw connection goes first, so that nothing waits on writing
			// a goodbye to a peer that is not there.
			t.conn.Close()
			session.Close()
		}
		t.mu.Lock()
		t.probe = nil
		t.mu.Unlock()
		close(p.done)
	}()
	return p
}

// answers reports whether the peer shows a sign of life within timeout. An
// answer to the ping counts, and so does any byte received meanwhile, because
// on a saturated link the answer may queue behind data.
func (t *tenant) answers(session *yamux.Session, timeout time.Duration) bool {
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
		return err == nil
	case <-t.released:
		return false
	case <-timer.C:
		return t.conn.received.Load() != before
	}
}

// settle waits until it is known whether t keeps its addresses, and reports
// true if it does. An error means ctx ended first.
func (t *tenant) settle(ctx context.Context, timeout time.Duration, logger *slog.Logger) (alive bool, err error) {
	select {
	case <-t.released:
		return false, nil
	case <-t.established:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	p := t.check(timeout, logger)
	select {
	case <-p.done:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	if p.alive {
		return true, nil
	}
	select {
	case <-t.released:
		return false, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// maxEarlyBytes bounds what watchPeer holds back. A client sends nothing
// between its hello and the reply, apart from a TLS alert as it leaves.
const maxEarlyBytes = 1024

// trackedConn counts the bytes received from the peer, which is the evidence
// answers relies on, and can notice the peer leaving while nobody reads.
type trackedConn struct {
	net.Conn
	received atomic.Uint64
	early    []byte // read by watchPeer, not yet by Read
}

func (c *trackedConn) Read(p []byte) (int, error) {
	if len(c.early) > 0 {
		n := copy(p, c.early)
		c.early = c.early[n:]
		return n, nil
	}
	n, err := c.Conn.Read(p)
	c.received.Add(uint64(n))
	return n, err
}

// watchPeer calls gone if the peer closes the connection before stop is
// called. Nothing else may read, and no read deadline may be set, meanwhile.
// Bytes that arrive are kept for Read.
func (c *trackedConn) watchPeer(gone func()) (stop func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, maxEarlyBytes)
		for len(c.early) < maxEarlyBytes {
			n, err := c.Conn.Read(buf[:maxEarlyBytes-len(c.early)])
			c.received.Add(uint64(n))
			c.early = append(c.early, buf[:n]...)
			if err != nil {
				var netErr net.Error
				if !errors.As(err, &netErr) || !netErr.Timeout() {
					gone()
				}
				return
			}
		}
		gone() // not a sluice client after all
	}()
	return func() {
		_ = c.Conn.SetReadDeadline(time.Now())
		<-done
		_ = c.Conn.SetReadDeadline(time.Time{})
	}
}

// want is one binding of a hello on its way to becoming a listener.
type want struct {
	addr *net.TCPAddr
	key  netip.AddrPort
	err  error // why it cannot be had
}

// claimable reports whether the address is known before it is bound; port 0 is
// not, and is recorded afterwards.
func (w *want) claimable() bool {
	return w.err == nil && w.key.Port() != 0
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

// claimAll takes every address in wants for t in one step. While some are held
// by tenants not in alive it takes nothing and returns those tenants, for the
// caller to settle first. Addresses held by a tenant in alive are refused.
func (r *registry) claimAll(wants []*want, t *tenant, alive map[*tenant]struct{}) (unsettled []*tenant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, holder := range r.holdersLocked(wants, t) {
		if _, ok := alive[holder]; !ok {
			unsettled = append(unsettled, holder)
		}
	}
	if len(unsettled) > 0 {
		return unsettled
	}
	for _, w := range wants {
		if w.claimable() {
			w.err = r.claimLocked(w.key, t)
		}
	}
	return nil
}

// holders lists the other tenants that stand in the way of t having wants.
func (r *registry) holders(wants []*want, t *tenant) []*tenant {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holdersLocked(wants, t)
}

func (r *registry) holdersLocked(wants []*want, t *tenant) (holders []*tenant) {
	seen := make(map[*tenant]struct{})
	for _, w := range wants {
		if !w.claimable() {
			continue
		}
		for _, held := range r.byPort[w.key.Port()] {
			if held.tenant == t || !held.blocks(w.key.Addr(), t) {
				continue
			}
			if _, ok := seen[held.tenant]; !ok {
				seen[held.tenant] = struct{}{}
				holders = append(holders, held.tenant)
			}
		}
	}
	return holders
}

// claim takes a single address for t, or says why not.
func (r *registry) claim(addr netip.AddrPort, t *tenant) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.claimLocked(addr, t)
}

func (r *registry) claimLocked(addr netip.AddrPort, t *tenant) error {
	for _, held := range r.byPort[addr.Port()] {
		if held.blocks(addr.Addr(), t) {
			if held.tenant == t {
				return errAddressRepeated
			}
			return errAddressTaken
		}
	}
	r.byPort[addr.Port()] = append(r.byPort[addr.Port()], claim{addr: addr.Addr(), tenant: t})
	return nil
}

// blocks reports whether this claim stands in the way of t having addr on the
// same port.
//
// A client may overlap its own wildcard with a more specific address, since
// both lead to it and the kernel prefers the specific one. Across clients any
// overlap is a conflict, or one could divert part of another's traffic.
func (c claim) blocks(addr netip.Addr, t *tenant) bool {
	if c.addr == addr {
		return true
	}
	return c.tenant != t && (c.addr.IsUnspecified() || addr.IsUnspecified())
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

// resolve turns a binding's address into the one to bind. It is done once, so
// the address claimed is the address bound. Like net.Listen it prefers IPv4
// when a name has both kinds, but it gives up when ctx ends.
func resolve(ctx context.Context, publicAddr string) (*net.TCPAddr, error) {
	host, portText, err := net.SplitHostPort(publicAddr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		return nil, err
	}
	if host == "" {
		return &net.TCPAddr{Port: port}, nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("no address for %q", host)
	}
	chosen := ips[0]
	for _, ip := range ips {
		if ip.IP.To4() != nil {
			chosen = ip
			break
		}
	}
	return &net.TCPAddr{IP: chosen.IP, Port: port, Zone: chosen.Zone}, nil
}

func resolveAll(ctx context.Context, bindings []Binding) []*want {
	wants := make([]*want, len(bindings))
	for i, b := range bindings {
		w := &want{}
		if addr, err := resolve(ctx, b.PublicAddr); err != nil {
			w.err = fmt.Errorf("reverse: %w", err)
		} else {
			w.addr, w.key = addr, canonicalAddr(addr)
		}
		wants[i] = w
	}
	return wants
}

// claimAll takes the addresses in wants for t, waiting for the fate of every
// session in the way. If ctx ends first, t gets none of them.
func (s *Server) claimAll(ctx context.Context, wants []*want, t *tenant) error {
	alive := make(map[*tenant]struct{})
	for {
		unsettled := s.bindings.claimAll(wants, t, alive)
		if len(unsettled) == 0 {
			return nil
		}
		for _, holder := range unsettled {
			keeps, err := holder.settle(ctx, s.livenessTimeout, s.deps.Logger)
			if err != nil {
				return err
			}
			if keeps {
				alive[holder] = struct{}{}
			}
		}
	}
}

// displaceDead closes the sessions that hold addresses in wants and no longer
// answer, and reports whether any went away.
func (s *Server) displaceDead(ctx context.Context, wants []*want, t *tenant) (freed bool) {
	for _, holder := range s.bindings.holders(wants, t) {
		if keeps, err := holder.settle(ctx, s.livenessTimeout, s.deps.Logger); err == nil && !keeps {
			freed = true
		}
	}
	return freed
}

// open binds an address that t has claimed.
func (s *Server) open(w *want, t *tenant) (*listen.Listener, error) {
	listener, err := s.openPublic(w.addr.String())
	if err != nil {
		if w.claimable() {
			s.bindings.drop(w.key, t)
		}
		return nil, err
	}
	if !w.claimable() {
		// The kernel picked a port nobody was bound to; record which one,
		// unless another client has just claimed it and is about to bind it.
		if err := s.bindings.claim(canonicalAddr(listener.Addr().(*net.TCPAddr)), t); err != nil {
			listener.Close()
			return nil, err
		}
	}
	return listener, nil
}
