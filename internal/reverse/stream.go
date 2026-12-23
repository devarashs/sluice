package reverse

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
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
// one call.
type muxConn struct {
	net.Conn

	writing sync.Mutex // held while writing to Conn
	body    int        // bytes of the current frame's body still to come

	mu       sync.Mutex // guards the fields below, never held while writing
	queue    []byte     // frames waiting for a frame boundary
	finished map[uint32]struct{}
}

func newMuxConn(conn net.Conn) *muxConn {
	return &muxConn{Conn: conn, finished: make(map[uint32]struct{})}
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
	if c.repeatsFIN(p) {
		return len(p), nil
	}
	n, err := c.Conn.Write(p)
	if err == nil && p[1] == muxTypeData {
		c.body = int(binary.BigEndian.Uint32(p[8:]))
	}
	return n, err
}

// repeatsFIN reports whether header is the library ending a stream this end has
// already finished. A second FIN is a protocol error that costs the peer the
// whole session.
func (c *muxConn) repeatsFIN(header []byte) bool {
	if header[1] != muxTypeWindowUpdate || binary.BigEndian.Uint16(header[2:]) != muxFlagFIN {
		return false
	}
	id := binary.BigEndian.Uint32(header[4:])
	c.mu.Lock()
	defer c.mu.Unlock()
	_, repeats := c.finished[id]
	delete(c.finished, id)
	return repeats
}

// forget drops the record of a finished stream for which the library had no FIN
// to send, because the peer had reset it. If the FIN is merely late, it is
// given time to come.
func (c *muxConn) forget(id uint32) {
	c.mu.Lock()
	_, pending := c.finished[id]
	c.mu.Unlock()
	if pending {
		time.AfterFunc(2*sessionWriteTimeout, func() {
			c.mu.Lock()
			delete(c.finished, id)
			c.mu.Unlock()
		})
	}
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
}

func (s *relayedStream) Read(p []byte) (int, error) {
	n, err := s.Stream.Read(p)
	if err != io.EOF {
		return n, err
	}
	if s.tunnel.IsClosed() {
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
	s.tunnel.conn.mu.Lock()
	s.tunnel.conn.finished[s.StreamID()] = struct{}{}
	s.tunnel.conn.mu.Unlock()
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
