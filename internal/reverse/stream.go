package reverse

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/devarashs/sluice/internal/relay"
)

// The yamux wire format can end one direction of a stream (a FIN) or abandon
// the stream (an RST), but the library offers neither on its own. Its Close
// sends a FIN and then gives the peer StreamCloseTimeout to finish before it
// resets the stream, so it can neither carry a long reply to a half-closed
// request nor stop a transfer at once.
//
// The types here add both without changing the protocol: they put the same
// standard frames on the wire between the ones the library writes. A peer that
// predates them understands the frames, but closes a stream completely on the
// first FIN, so half-close works only when both ends have this code.

// The parts of the yamux frame header used here: version, type, flags, stream
// id and length, big endian.
const (
	muxHeaderSize       = 12
	muxTypeData         = 0
	muxTypeWindowUpdate = 1
	muxTypeGoAway       = 3
	muxFlagSYN          = 1 << 0
	muxFlagACK          = 1 << 1
	muxFlagFIN          = 1 << 2
	muxFlagRST          = 1 << 3
)

func muxFrame(flags uint16, id uint32) []byte {
	frame := make([]byte, muxHeaderSize)
	frame[1] = muxTypeWindowUpdate
	binary.BigEndian.PutUint16(frame[2:], flags)
	binary.BigEndian.PutUint32(frame[4:], id)
	return frame
}

// muxConn is the connection under a yamux session. It lets frames of our own
// go out between the library's, which writes each header and each body with
// one call, and follows what each end has said about every stream, which the
// library does not reveal.
type muxConn struct {
	net.Conn

	writing sync.Mutex // held while writing to Conn
	body    int        // bytes of the current frame's body still to come

	header  [muxHeaderSize]byte // the frame header being read, by the one reader
	filled  int                 // how much of it has been
	arrived int                 // bytes of the body after it still to be read

	mu      sync.Mutex // guards the fields below, never held while writing
	queue   []byte     // frames waiting for a frame boundary
	streams map[uint32]*muxStream

	// leaving is closed when the peer says that it takes no more streams.
	leaving chan struct{}
	left    sync.Once
}

// muxStream is what has been said about one stream, from the SYN that opens it
// until this end is done with it.
type muxStream struct {
	acknowledged bool // by this end
	peerFinished bool // the peer has sent its FIN
	finished     bool // this end has sent a FIN of its own
	repeated     bool // and has held back the library's
}

func newMuxConn(conn net.Conn) *muxConn {
	return &muxConn{Conn: conn, streams: make(map[uint32]*muxStream), leaving: make(chan struct{})}
}

func (c *muxConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	for rest := p[:n]; len(rest) > 0; {
		if c.arrived > 0 {
			skip := min(c.arrived, len(rest))
			c.arrived -= skip
			rest = rest[skip:]
			continue
		}
		copied := copy(c.header[c.filled:], rest)
		c.filled += copied
		rest = rest[copied:]
		if c.filled < muxHeaderSize {
			break
		}
		c.filled = 0
		c.received(c.header[:])
		if c.header[1] == muxTypeData {
			c.arrived = int(binary.BigEndian.Uint32(c.header[8:]))
		}
	}
	return n, err
}

// received notes a frame header from the peer.
func (c *muxConn) received(header []byte) {
	if header[1] == muxTypeGoAway {
		c.left.Do(func() { close(c.leaving) })
		return
	}
	flags := binary.BigEndian.Uint16(header[2:])
	if header[1] > muxTypeWindowUpdate || flags == 0 {
		return
	}
	id := binary.BigEndian.Uint32(header[4:])
	c.mu.Lock()
	defer c.mu.Unlock()
	if flags&muxFlagSYN != 0 {
		c.streams[id] = &muxStream{}
	}
	if stream := c.streams[id]; stream != nil && flags&muxFlagFIN != 0 {
		stream.peerFinished = true
	}
}

// sending notes a frame header from the library and reports whether to send it.
//
// Not to be sent is the library's FIN for a stream this end has already
// finished: a second one is a protocol error that costs the peer the session.
func (c *muxConn) sending(header []byte) bool {
	flags := binary.BigEndian.Uint16(header[2:])
	if header[1] > muxTypeWindowUpdate || flags == 0 {
		return true
	}
	id := binary.BigEndian.Uint32(header[4:])
	c.mu.Lock()
	defer c.mu.Unlock()
	if flags&muxFlagSYN != 0 {
		c.streams[id] = &muxStream{}
	}
	stream := c.streams[id]
	switch {
	case stream == nil:
	case flags&muxFlagRST != 0:
		delete(c.streams, id)
	case flags&muxFlagACK != 0:
		stream.acknowledged = true
	case flags == muxFlagFIN && stream.finished:
		stream.repeated = true
		return false
	}
	return true
}

// note applies f to what is known about a stream, if it is still followed.
func (c *muxConn) note(id uint32, f func(*muxStream)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if stream := c.streams[id]; stream != nil {
		f(stream)
	}
}

func (c *muxConn) Write(p []byte) (int, error) {
	c.writing.Lock()
	defer c.writing.Unlock()
	if c.body > 0 {
		n, err := c.Conn.Write(p)
		c.body -= n
		if err == nil {
			err = c.flushLocked()
		}
		return n, err
	}
	if len(p) != muxHeaderSize {
		return 0, errors.New("reverse: unexpected write inside a yamux frame header")
	}
	// Frames queued before this one go first, so that a reset cannot overtake
	// the end of the stream it follows.
	if err := c.flushLocked(); err != nil {
		return 0, err
	}
	if !c.sending(p) {
		return len(p), nil
	}
	n, err := c.Conn.Write(p)
	if err == nil && p[1] == muxTypeData {
		c.body = int(binary.BigEndian.Uint32(p[8:]))
	}
	return n, err
}

// forget stops following a stream that the library has closed. If the
// library's FIN still has to be held back, because the connection is stuck, it
// is given time to come.
func (c *muxConn) forget(id uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stream := c.streams[id]
	if stream == nil {
		return
	}
	if !stream.finished || stream.repeated {
		delete(c.streams, id)
		return
	}
	time.AfterFunc(2*sessionWriteTimeout, func() {
		c.mu.Lock()
		delete(c.streams, id)
		c.mu.Unlock()
	})
}

// flushLocked writes the queue if the last frame is complete. If it is not, the
// Write that completes it flushes.
func (c *muxConn) flushLocked() error {
	if c.body > 0 {
		return nil
	}
	c.mu.Lock()
	queue := c.queue
	c.queue = nil
	c.mu.Unlock()
	if len(queue) == 0 {
		return nil
	}
	_, err := c.Conn.Write(queue)
	return err
}

// send queues a frame and has it written without waiting, since the connection
// may be stuck. A write error needs no handling here: it breaks the connection,
// which the session notices by itself.
func (c *muxConn) send(flags uint16, id uint32) {
	c.mu.Lock()
	c.queue = append(c.queue, muxFrame(flags, id)...)
	c.mu.Unlock()
	go func() {
		c.writing.Lock()
		defer c.writing.Unlock()
		_ = c.flushLocked()
	}()
}

// tunnel is a yamux session whose streams can be half-closed and reset.
type tunnel struct {
	*yamux.Session
	conn  *muxConn
	ended context.Context // done once the session is
}

func newTunnel(conn net.Conn, cfg *yamux.Config, start func(io.ReadWriteCloser, *yamux.Config) (*yamux.Session, error)) (*tunnel, error) {
	mux := newMuxConn(conn)
	session, err := start(mux, cfg)
	if err != nil {
		return nil, err
	}
	ended, cancel := context.WithCancel(context.Background())
	go func() {
		<-session.CloseChan()
		cancel()
	}()
	return &tunnel{Session: session, conn: mux, ended: ended}, nil
}

// flushTimeout bounds how long a session that is done waits for its peer to
// have received everything.
const flushTimeout = 2 * time.Second

// flush waits until the peer has received all that was sent. Closing the
// connection while the peer's window updates are still coming in would make
// the kernel reset it, and the peer would lose what it had not read yet.
func (t *tunnel) flush() {
	received := make(chan struct{})
	go func() {
		_, _ = t.Ping() // answered in order, or fails with the session
		close(received)
	}()
	select {
	case <-received:
	case <-time.After(flushTimeout):
	}
}

// abort ends the session without a goodbye, which a stuck peer could delay.
func (t *tunnel) abort() {
	conn := t.conn.Conn
	if wrapped, ok := conn.(*tls.Conn); ok {
		conn = wrapped.NetConn()
	}
	conn.Close()
	t.Session.Close()
}

// open is OpenStream with a tunnelStream.
func (t *tunnel) open() (*tunnelStream, error) {
	stream, err := t.OpenStream()
	if err != nil {
		return nil, err
	}
	return &tunnelStream{Stream: stream, tunnel: t}, nil
}

// accept is AcceptStream with a tunnelStream.
func (t *tunnel) accept() (*tunnelStream, error) {
	stream, err := t.AcceptStream()
	if err != nil {
		return nil, err
	}
	// The library does not acknowledge a stream whose FIN arrived first. The
	// peer counts it as still opening until it ends, and can open no more once
	// AcceptBacklog of them do.
	acknowledged := true
	t.conn.note(stream.StreamID(), func(s *muxStream) { acknowledged, s.acknowledged = s.acknowledged, true })
	if !acknowledged {
		t.conn.send(muxFlagACK, stream.StreamID())
	}
	return &tunnelStream{Stream: stream, tunnel: t}, nil
}

// tunnelStream is one tunnelled connection.
type tunnelStream struct {
	*yamux.Stream
	tunnel *tunnel

	mu       sync.Mutex
	finished bool // our FIN is on its way
	closed   bool
	unwatch  func() bool // stops waiting for the session to end
}

// relay carries bytes between the stream and local until both directions have
// finished, or until the session ends with nothing left to deliver. fromStream
// says that the stream is where the user is, as it is on the client.
func (s *tunnelStream) relay(ctx context.Context, local net.Conn, fromStream bool, opts relay.Options) relay.Result {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream := &relayedStream{tunnelStream: s, sessionEnded: cancel}
	local = &localConn{Conn: local}
	if fromStream {
		return relay.Pipe(ctx, stream, local, opts)
	}
	return relay.Pipe(ctx, local, stream, opts)
}

// relayedStream tells the end of a stream from the end of its session, both of
// which the library reports as EOF. After the first the other direction may
// carry on; after the second it has nowhere to go.
type relayedStream struct {
	*tunnelStream
	sessionEnded func()
	wrote        atomic.Bool
}

func (s *relayedStream) Write(p []byte) (int, error) {
	s.wrote.Store(true)
	return s.Stream.Write(p)
}

// Abort resets the stream, so that the peer does not take what it has for all
// there was.
func (s *relayedStream) Abort() {
	_ = s.SetDeadline(time.Now())
	afterDelivery(s.wrote.Load(), s.reset)
}

// localConn is the connection at this end of the tunnel, to a user or a target.
type localConn struct {
	net.Conn
	wrote atomic.Bool
}

func (c *localConn) Write(p []byte) (int, error) {
	c.wrote.Store(true)
	return c.Conn.Write(p)
}

func (c *localConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return c.Conn.Close()
}

// Abort resets the connection, for the same reason as relayedStream.Abort.
func (c *localConn) Abort() {
	_ = c.SetDeadline(time.Now())
	afterDelivery(c.wrote.Load(), func() {
		if tcp, ok := c.Conn.(*net.TCPConn); ok {
			_ = tcp.SetLinger(0)
		}
		c.Conn.Close()
	})
}

// deliveryGrace is how long a reset is held back behind data.
const deliveryGrace = time.Second

// afterDelivery runs reset, but if anything was written it first leaves that
// some time to reach its reader. A reset overtakes data, and some servers send
// a complete reply and then reset because they did not read all of the request.
func afterDelivery(wrote bool, reset func()) {
	if wrote {
		time.AfterFunc(deliveryGrace, reset)
		return
	}
	reset()
}

func (s *relayedStream) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	if err != io.EOF {
		return n, err
	}
	peerFinished := false
	s.tunnel.conn.note(s.StreamID(), func(m *muxStream) { peerFinished = m.peerFinished })
	if !peerFinished && s.tunnel.IsClosed() {
		return n, yamux.ErrSessionShutdown
	}
	s.mu.Lock()
	if !s.closed && s.unwatch == nil {
		s.unwatch = context.AfterFunc(s.tunnel.ended, s.sessionEnded)
	}
	s.mu.Unlock()
	return n, io.EOF
}

// CloseWrite tells the peer that nothing more is coming, while what it still
// has to say can be read for as long as it takes. Write must not be called
// after it.
func (s *tunnelStream) CloseWrite() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.finished {
		return nil
	}
	s.finished = true
	s.tunnel.conn.note(s.StreamID(), func(m *muxStream) { m.finished = true })
	s.tunnel.conn.send(muxFlagFIN, s.StreamID())
	return nil
}

// Close ends both directions without waiting for the peer, and unblocks a Read
// or Write in progress, which the library's Close alone does not promise. If
// the peer has not finished within the session's StreamCloseTimeout, the
// library resets the stream.
func (s *tunnelStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.unwatch != nil {
		s.unwatch()
	}
	_ = s.SetDeadline(time.Now())
	go func() {
		// This waits for the library's FIN to be written, which can take as
		// long as sessionWriteTimeout on a stuck connection.
		s.Stream.Close()
		s.tunnel.conn.forget(s.StreamID())
	}()
	return nil
}

// reset closes the stream and tells the peer at once that it is abandoned.
func (s *tunnelStream) reset() {
	s.tunnel.conn.send(muxFlagRST, s.StreamID())
	s.Close()
}
