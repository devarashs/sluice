package reverse

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/devarashs/sluice/internal/app"
	"github.com/devarashs/sluice/internal/certs"
	"github.com/devarashs/sluice/internal/config"
	"github.com/devarashs/sluice/internal/limits"
	"github.com/devarashs/sluice/internal/listen"
	"github.com/devarashs/sluice/internal/logging"
	"github.com/devarashs/sluice/internal/metrics"
	"github.com/devarashs/sluice/internal/serving"
)

// ServerMode is the label the reverse server reports in metrics.
const ServerMode = "reverse-server"

// ServerConfig is the `sluice reverse server` configuration file. The server
// runs on the public host: clients dial its tunnel address over TLS, and it
// opens each client's requested public ports and carries user connections to
// that client over the multiplexed session.
type ServerConfig struct {
	app.Common
	serving.Config

	// TunnelListenAddr is where clients connect over TLS.
	TunnelListenAddr string `json:"tunnelListenAddr"`
	// Token is the shared secret every client must present.
	Token string `json:"token"`
	// CertFile and KeyFile hold the server's certificate, generated when
	// neither exists. Defaults reverse-server.crt and reverse-server.key.
	CertFile string `json:"certFile"`
	KeyFile  string `json:"keyFile"`
	// CertHosts are the SANs written into a generated certificate. Pinning
	// ignores them. Default localhost.
	CertHosts []string `json:"certHosts"`
	// HandshakeTimeout bounds TLS plus the client hello. Default 10s.
	HandshakeTimeout config.Duration `json:"handshakeTimeout"`
	// MaxClients caps simultaneous authenticated client sessions. Default 128.
	MaxClients int `json:"maxClients"`
	// MaxPendingClients caps tunnel connections that have not authenticated
	// yet. When it is reached, the oldest connection of the busiest source is
	// closed to admit a new one. Default 256, or maxClients if that is more,
	// so that every client can reconnect at once.
	MaxPendingClients int `json:"maxPendingClients"`
	// TunnelPerClient rate-limits new connections to the tunnel address per
	// client address, separately from limits.perClient, which covers users of
	// the public ports. It is always on. The defaults suit every client being
	// behind one address: a burst of maxClients, and a rate that lets all of
	// them through again every ten seconds, at least 10 per second.
	TunnelPerClient limits.PerClientConfig `json:"tunnelPerClient"`
	// StreamWindow is how much one tunnelled connection may have in flight
	// towards this end, and so how much memory it can take here while its
	// local reader is slow. Default 1MiB, from 256KiB to 64MiB. The two ends
	// may differ.
	StreamWindow config.ByteSize `json:"streamWindow"`
}

// Defaults applied by Validate.
const (
	DefaultServerCertFile   = "reverse-server.crt"
	DefaultServerKeyFile    = "reverse-server.key"
	DefaultMaxClients       = 128
	DefaultHandshakeTimeout = 10 * time.Second

	DefaultMaxPendingClients = 256
	DefaultTunnelRate        = 10
)

// Validate applies defaults and checks every field.
func (c *ServerConfig) Validate() error {
	if err := c.Common.Validate(); err != nil {
		return err
	}
	if err := c.Config.Validate(); err != nil {
		return err
	}
	if err := config.ListenAddr("tunnelListenAddr", c.TunnelListenAddr); err != nil {
		return err
	}
	if err := config.Require("token", c.Token); err != nil {
		return err
	}
	if c.CertFile == "" {
		c.CertFile = DefaultServerCertFile
	}
	if c.KeyFile == "" {
		c.KeyFile = DefaultServerKeyFile
	}
	if c.CertFile == c.KeyFile {
		return config.Invalid("keyFile", "must differ from certFile")
	}
	if len(c.CertHosts) == 0 {
		c.CertHosts = []string{"localhost"}
	}
	if c.HandshakeTimeout == 0 {
		c.HandshakeTimeout = config.Duration(DefaultHandshakeTimeout)
	}
	if c.MaxClients < 0 {
		return config.Invalid("maxClients", "must not be negative, got %d", c.MaxClients)
	}
	if c.MaxClients == 0 {
		c.MaxClients = DefaultMaxClients
	}
	if err := validateStreamWindow(&c.StreamWindow); err != nil {
		return err
	}
	if c.MaxPendingClients < 0 {
		return config.Invalid("maxPendingClients", "must not be negative, got %d", c.MaxPendingClients)
	}
	if c.MaxPendingClients == 0 {
		c.MaxPendingClients = max(DefaultMaxPendingClients, c.MaxClients)
	}
	if c.TunnelPerClient.ConnectionsPerSecond == 0 {
		c.TunnelPerClient.ConnectionsPerSecond = max(DefaultTunnelRate, float64(c.MaxClients)/10)
	}
	if rate := c.TunnelPerClient.ConnectionsPerSecond; c.TunnelPerClient.Burst == 0 && rate > 0 && rate < math.MaxInt32 {
		// Every client may sit behind one NAT and reconnect at once.
		c.TunnelPerClient.Burst = max(int(math.Ceil(rate)), c.MaxClients)
	}
	return c.TunnelPerClient.Validate("tunnelPerClient")
}

// Server is a bound `sluice reverse server` instance.
type Server struct {
	cfg       *ServerConfig
	deps      app.Deps
	tlsConfig *tls.Config
	tunnel    net.Listener
	clientCap *limits.Concurrency
	metrics   *metrics.Connections
	badClient *logging.Throttle

	// pending and tunnelRate protect the tunnel port before a peer has proved
	// it holds the token. refused throttles the logging of what they turn away.
	pending    *pendingSet
	tunnelRate *limits.PerClient
	refused    *logging.Throttle

	// bindings makes every public address the property of one session.
	// openPublic binds one, and livenessTimeout is how long the holder of a
	// contested address has to answer; both are fields so tests can set them.
	bindings        *registry
	openPublic      func(addr string) (*listen.Listener, error)
	livenessTimeout time.Duration

	clients atomic.Int64 // connected client sessions

	// live is the set of public listeners across all clients, summed on a
	// metrics scrape. retired* carry the counters of listeners already torn
	// down so the totals stay monotonic.
	mu              sync.Mutex
	live            map[*listen.Listener]struct{}
	retiredAccepted uint64
	retiredRejected uint64
}

// NewServer loads or generates the certificate and binds the tunnel address.
// cfg must have passed Validate.
func NewServer(cfg *ServerConfig, deps app.Deps) (*Server, error) {
	cert, generated, err := certs.EnsureServer(cfg.CertFile, cfg.KeyFile, cfg.CertHosts)
	if err != nil {
		return nil, err
	}
	fingerprint := certs.Fingerprint(cert.Leaf)
	if generated {
		deps.Logger.Info("generated a new certificate; copy the certificate file to every reverse client as its pinnedCertFile",
			"certFile", cfg.CertFile, "fingerprint", fingerprint)
	} else {
		deps.Logger.Info("loaded certificate", "certFile", cfg.CertFile, "fingerprint", fingerprint)
	}

	tunnelRate, err := limits.NewPerClient(cfg.TunnelPerClient)
	if err != nil {
		return nil, fmt.Errorf("reverse server: %w", err)
	}

	// One set of limits for every binding of every client.
	guards, err := cfg.Guards()
	if err != nil {
		return nil, fmt.Errorf("reverse server: %w", err)
	}
	if cfg.Limits.MaxConnections == 0 {
		deps.Logger.Warn("limits.maxConnections is not set: user connections, and the memory slow users can take, are not capped",
			"streamWindow", cfg.StreamWindow.String())
	}

	// A plain TCP listener: handleClient wraps each connection in tls.Server
	// itself so it can drive the handshake under a deadline. Using tls.Listen
	// here would wrap it a second time.
	tunnel, err := net.Listen("tcp", cfg.TunnelListenAddr)
	if err != nil {
		return nil, fmt.Errorf("reverse server: listen %s: %w", cfg.TunnelListenAddr, err)
	}

	s := &Server{
		cfg:       cfg,
		deps:      deps,
		tlsConfig: certs.ServerConfig(cert),
		tunnel:    tunnel,
		clientCap: limits.NewConcurrency(cfg.MaxClients),
		badClient: logging.NewThrottle(time.Second),
		live:      make(map[*listen.Listener]struct{}),
		bindings:  newRegistry(),

		pending:    newPendingSet(cfg.MaxPendingClients),
		tunnelRate: tunnelRate,
		refused:    logging.NewThrottle(time.Second),

		livenessTimeout: livenessTimeout,
	}
	s.openPublic = func(addr string) (*listen.Listener, error) { return cfg.ListenGuarded(addr, guards, deps.Logger) }
	s.metrics = metrics.NewConnections(deps.Registry, ServerMode, metrics.ConnectionSources{
		Accepted:       s.totalAccepted,
		Active:         s.totalActive,
		RejectedByRate: s.totalRejected,
	})
	return s, nil
}

// Addr is the bound tunnel address.
func (s *Server) Addr() net.Addr {
	return s.tunnel.Addr()
}

// Serve accepts client sessions until ctx ends, then stops and waits for the
// sessions in flight to finish. It returns early only if the tunnel listener
// is closed by something else.
func (s *Server) Serve(ctx context.Context) error {
	s.deps.Logger.Info("reverse server", "tunnel", s.Addr().String(), "maxClients", s.cfg.MaxClients)
	s.deps.Ready.Set(nil)
	defer s.deps.Ready.Set(errors.New("shutting down"))

	var sessions sync.WaitGroup
	go func() {
		<-ctx.Done()
		s.tunnel.Close()
	}()

	err := s.acceptClients(ctx, &sessions)
	sessions.Wait()
	return err
}

// acceptClients hands every admissible tunnel connection to its own goroutine
// until ctx ends.
func (s *Server) acceptClients(ctx context.Context, sessions *sync.WaitGroup) error {
	var backoff time.Duration
	for {
		raw, err := s.tunnel.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return fmt.Errorf("reverse server: tunnel listener closed unexpectedly: %w", err)
			}
			// Most likely out of descriptors, which retrying at once would
			// turn into a busy loop.
			backoff = listen.NextAcceptBackoff(backoff)
			s.refused.Log(s.deps.Logger, slog.LevelWarn, "tunnel accept failed; retrying", "error", err, "retryIn", backoff)
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return nil
			}
			continue
		}
		backoff = 0

		if addr, ok := limits.ClientAddr(raw.RemoteAddr()); ok && !s.tunnelRate.Allow(addr) {
			s.refused.Log(s.deps.Logger, slog.LevelWarn, "tunnel connection refused by rate limit", "client", addr.String())
			raw.Close()
			continue
		}
		entry, displaced := s.pending.add(raw)
		if displaced {
			s.refused.Log(s.deps.Logger, slog.LevelWarn, "too many unauthenticated tunnel connections; closed one to admit another", "maxPendingClients", s.cfg.MaxPendingClients)
		}
		sessions.Add(1)
		go func() {
			defer sessions.Done()
			defer s.pending.remove(entry)
			s.handleClient(ctx, raw, entry)
		}()
	}
}

// handleClient runs one client session start to finish: TLS, authenticate,
// bind the requested public addresses, then multiplex user connections over
// yamux until the session ends.
func (s *Server) handleClient(ctx context.Context, raw net.Conn, entry *pendingConn) {
	clientAddr := raw.RemoteAddr().String()
	tracked := &trackedConn{Conn: raw}
	conn := tls.Server(tracked, s.tlsConfig)

	// Until the session runs there is nothing to drain, so shutdown just cuts
	// the connection.
	keep := context.AfterFunc(ctx, func() { raw.Close() })
	defer keep()

	// One deadline covers the TLS handshake and the client hello together, so
	// a peer that connects and stalls is cut off.
	_ = raw.SetDeadline(time.Now().Add(s.cfg.HandshakeTimeout.Duration()))
	if err := conn.HandshakeContext(ctx); err != nil {
		s.badClient.Log(s.deps.Logger, slog.LevelWarn, "client tls handshake failed", "client", clientAddr, "error", err)
		conn.Close()
		return
	}

	hello, err := ReadClientHello(conn, s.cfg.Token)
	if err != nil {
		s.badClient.Log(s.deps.Logger, slog.LevelWarn, "client hello rejected", "client", clientAddr, "error", err)
		_ = WriteServerHello(conn, RejectHello(err))
		conn.Close()
		return
	}

	// Claiming addresses can take a while. The client may give up meanwhile and
	// try again, and must not then find this attempt in its way.
	_ = raw.SetDeadline(time.Time{})
	claimCtx, cancel := context.WithTimeout(ctx, s.claimBudget())
	defer cancel()
	stopWatching := sync.OnceFunc(tracked.watchPeer(cancel))
	defer stopWatching()

	// Authenticated: move from the pending set to a session slot. A connection
	// displaced before it got there is already closed.
	self := newTenant(clientAddr, tracked)
	wants := resolveAll(claimCtx, hello.Bindings)
	if !s.acquireSlot(claimCtx, wants, self) {
		s.refused.Log(s.deps.Logger, slog.LevelWarn, "client rejected: at maxClients", "maxClients", s.cfg.MaxClients, "client", clientAddr)
		_ = raw.SetWriteDeadline(time.Now().Add(s.cfg.HandshakeTimeout.Duration()))
		_ = WriteServerHello(conn, ServerHello{Status: StatusError})
		conn.Close()
		return
	}
	defer s.clientCap.Release()
	if !s.pending.remove(entry) {
		conn.Close()
		return
	}

	listeners, results, err := s.bindAll(claimCtx, hello.Bindings, wants, self)
	defer s.unbind(listeners, self)
	stopWatching()
	if err != nil {
		// Refusing only some addresses would leave the client running without
		// them, so let it start over instead.
		s.deps.Logger.Info("client left, or its addresses stayed contested, before they could be bound", "client", clientAddr, "error", err)
		raw.Close()
		return
	}
	// The reply gets a deadline of its own, since binding may have used up the
	// first, so a peer that stops reading cannot hold the session slot.
	_ = raw.SetDeadline(time.Now().Add(s.cfg.HandshakeTimeout.Duration()))
	if err := WriteServerHello(conn, ServerHello{Status: StatusAccepted, Results: results}); err != nil {
		s.deps.Logger.Warn("failed to send server hello", "client", clientAddr, "error", err)
		raw.Close()
		return
	}
	_ = raw.SetDeadline(time.Time{})
	bound := countBound(results)
	if bound == 0 {
		s.deps.Logger.Warn("no requested address could be bound; dropping client", "client", clientAddr)
		conn.Close()
		return
	}

	session, err := newTunnel(conn, sessionConfig(logWriter{s.deps.Logger}, s.cfg.StreamWindow), yamux.Server)
	if err != nil {
		s.deps.Logger.Warn("failed to start session", "client", clientAddr, "error", err)
		conn.Close()
		return
	}
	self.establish(session.Session)
	keep()
	s.clients.Add(1)
	s.deps.Logger.Info("client connected", "client", clientAddr, "bound", bound, "requested", len(hello.Bindings))

	s.runSession(ctx, session, listeners, self)

	s.clients.Add(-1)
	session.flush()
	session.Close()
	conn.Close()
	s.deps.Logger.Info("client disconnected", "client", clientAddr)
}

// claimBudget bounds how long one hello may wait for the sessions in its way:
// long enough for one to finish its handshake and then fail its liveness check,
// with room to spare.
func (s *Server) claimBudget() time.Duration {
	return s.cfg.HandshakeTimeout.Duration() + 4*s.livenessTimeout
}

// acquireSlot takes a session slot. When none is free, the slot may be held by
// this very client's previous session, which lost its network without a FIN, so
// sessions that hold the wanted addresses and no longer answer are closed first.
func (s *Server) acquireSlot(ctx context.Context, wants []*want, self *tenant) bool {
	if s.clientCap.TryAcquire() {
		return true
	}
	return s.displaceDead(ctx, wants, self) && s.clientCap.Acquire(ctx) == nil
}

// boundListener pairs a bound public listener with the id the client gave the
// binding, so a stream can be tagged with it.
type boundListener struct {
	id       uint16
	listener *listen.Listener
}

// bindAll tries to open every requested public address and returns the
// listeners that succeeded alongside a result for every request in order. An
// error means ctx ended before the addresses could be claimed; some listeners
// may still be returned with it, for the caller to close.
func (s *Server) bindAll(ctx context.Context, bindings []Binding, wants []*want, self *tenant) ([]boundListener, []BindResult, error) {
	if err := s.claimAll(ctx, wants, self); err != nil {
		return nil, nil, err
	}
	results := make([]BindResult, len(wants))
	var bound []boundListener
	for i, w := range wants {
		var l *listen.Listener
		err := w.err
		if err == nil {
			l, err = s.open(w, self)
		}
		if err != nil {
			results[i] = BindResult{OK: false, Message: bindFailureMessage(err)}
			s.deps.Logger.Warn("could not bind requested address", "client", self.client, "address", bindings[i].PublicAddr, "error", err)
			continue
		}
		results[i] = BindResult{OK: true}
		bound = append(bound, boundListener{id: uint16(i), listener: l})
	}
	return bound, results, ctx.Err()
}

// runSession serves every bound public listener, opening a stream to the
// client for each user connection, until the session closes, the client
// starts to shut down, or ctx ends.
func (s *Server) runSession(ctx context.Context, session *tunnel, listeners []boundListener, self *tenant) {
	sessionCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// End the session's serving when yamux reports the peer has gone, and give
	// its addresses back at once rather than after the drain, so the client can
	// have them again as soon as it reconnects.
	go func() {
		select {
		case <-session.CloseChan():
		case <-sessionCtx.Done():
		}
		cancel()
		s.unbind(listeners, self)
	}()

	s.trackListeners(listeners, true)
	defer s.trackListeners(listeners, false)

	var loops sync.WaitGroup
	for _, bl := range listeners {
		loops.Add(1)
		go func(bl boundListener) {
			defer loops.Done()
			handler := s.streamHandler(session, self, bl.id, cancel)
			// A public listener's Serve returns when sessionCtx ends.
			_ = bl.listener.Serve(sessionCtx, handler)
		}(bl)
	}
	loops.Wait()
}

// streamHandler returns the per-user-connection handler for one binding: open
// a stream, tag it with the binding id, and relay. It calls stopAccepting when
// the client takes no more connections.
func (s *Server) streamHandler(session *tunnel, self *tenant, bindingID uint16, stopAccepting func()) listen.Handler {
	return func(ctx context.Context, user net.Conn) {
		// ctx ends once the drain timeout has passed, for every connection of
		// the session at about the same time. If the client is stuck, only
		// closing the session frees a write in progress. The raw connection
		// goes first, so that no goodbye is waited for.
		stop := context.AfterFunc(ctx, func() {
			self.conn.Close()
			session.Close()
		})
		defer stop()
		stream, err := session.open()
		if errors.Is(err, yamux.ErrRemoteGoAway) {
			// The client is shutting down. Give up its addresses and let what
			// is in flight finish.
			stopAccepting()
		}
		if err != nil {
			// The session is gone; count it like an unreachable next hop and
			// let the session teardown proceed.
			s.metrics.DialFailed()
			user.Close()
			return
		}
		if err := WriteStreamHeader(stream, bindingID); err != nil {
			s.metrics.DialFailed()
			stream.reset()
			user.Close()
			return
		}
		result := stream.relay(ctx, user, false, s.cfg.RelayOptions())
		s.metrics.RecordRelay(result)
	}
}

// trackListeners adds or removes listeners from the live set used for
// metrics, folding a removed listener's counters into the retired totals.
func (s *Server) trackListeners(listeners []boundListener, add bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, bl := range listeners {
		if add {
			s.live[bl.listener] = struct{}{}
			continue
		}
		if _, ok := s.live[bl.listener]; ok {
			stats := bl.listener.Stats()
			s.retiredAccepted += stats.Accepted
			s.retiredRejected += stats.RejectedByRate
			delete(s.live, bl.listener)
		}
	}
}

func (s *Server) totalAccepted() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := s.retiredAccepted
	for l := range s.live {
		total += l.Stats().Accepted
	}
	return total
}

func (s *Server) totalRejected() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := s.retiredRejected
	for l := range s.live {
		total += l.Stats().RejectedByRate
	}
	return total
}

func (s *Server) totalActive() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	total := 0
	for l := range s.live {
		total += l.Stats().Active
	}
	return total
}

// unbind closes a session's public listeners and only then frees its
// addresses. It is safe to call more than once.
func (s *Server) unbind(listeners []boundListener, self *tenant) {
	for _, bl := range listeners {
		bl.listener.Close()
	}
	s.bindings.release(self)
}

// countBound counts the successful results.
func countBound(results []BindResult) int {
	n := 0
	for _, r := range results {
		if r.OK {
			n++
		}
	}
	return n
}

// bindFailureMessage keeps the reason short for the wire.
func bindFailureMessage(err error) string {
	msg := err.Error()
	if len(msg) > maxMessageLen {
		return msg[:maxMessageLen]
	}
	return msg
}

// RunServer is the app.Main for `sluice reverse server`.
func RunServer(ctx context.Context, cfg *ServerConfig, deps app.Deps) error {
	server, err := NewServer(cfg, deps)
	if err != nil {
		return fmt.Errorf("reverse server: %w", err)
	}
	return server.Serve(ctx)
}
