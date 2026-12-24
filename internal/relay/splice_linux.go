//go:build linux

package relay

import (
	"io"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// spliceSupported is true where io.Copy between two *net.TCPConn moves data
// inside the kernel with splice(2). The standard library does the splice; this
// constant only decides whether to hand it raw TCP connections or wrap them
// and copy through a pooled buffer.
const spliceSupported = true

// splicer copies one direction of a TCP pair a chunk at a time.
//
// The standard library's splice takes a pipe before it waits for data, so
// asking it to copy an idle connection keeps a pipe open for as long as the
// silence lasts. A splicer waits first, without a pipe, and then asks for no
// more than has already arrived, so the call returns at once and its pipe goes
// back to the standard library's pool.
type splicer struct {
	dst, src *net.TCPConn
	raw      syscall.RawConn
	// limited is the io.LimitedReader the standard library recognises as a
	// bounded splice, kept here to spare an allocation per chunk.
	limited io.LimitedReader
	// arrived is what the last call to poll found in the receive queue. Zero
	// after a wait means end of stream, an error, or something only a plain
	// read can sort out.
	arrived int
	// woken is set once poll has made the runtime wait for src, so the next
	// call goes straight to measuring what arrived.
	woken bool
	// ready is s.poll, bound once to spare an allocation per chunk.
	ready func(fd uintptr) bool
}

func newSplicer(dst, src net.Conn) (*splicer, error) {
	s := &splicer{dst: dst.(*net.TCPConn), src: src.(*net.TCPConn)}
	raw, err := s.src.SyscallConn()
	if err != nil {
		return nil, err
	}
	s.raw = raw
	s.limited.R = s.src
	s.ready = s.poll
	return s, nil
}

// next waits until src has something, moves up to spliceChunk bytes of it to
// dst, and returns how many. It returns io.EOF once src has ended.
func (s *splicer) next() (int64, error) {
	s.woken = false
	if err := s.raw.Read(s.ready); err != nil {
		return 0, err
	}
	if s.arrived > 0 {
		s.limited.N = int64(min(s.arrived, spliceChunk))
		copied, err := io.Copy(s.dst, &s.limited)
		if copied > 0 || err != nil {
			return copied, err
		}
	}

	// Readable, yet nothing to splice. A read tells end of stream from an
	// error, and gets past anything else, such as an urgent-data mark.
	small := make([]byte, 512)
	n, err := s.src.Read(small)
	if n > 0 {
		written, writeErr := s.dst.Write(small[:n])
		return int64(written), writeErr
	}
	return 0, err
}

// poll reports whether src is worth reading, leaving the size of its receive
// queue in arrived. Returning false makes the runtime's poller wait for src.
// It never consumes data or a pending error, so whoever reads next sees both.
func (s *splicer) poll(fd uintptr) bool {
	// The previous chunk usually emptied the queue, so expect nothing: finding
	// that out with a single system call keeps small messages cheap.
	if !s.woken && !readable(fd) {
		s.woken = true
		return false
	}
	if s.arrived = queued(fd); s.arrived > 0 {
		return true
	}
	if !readable(fd) {
		return false
	}
	// Either src has ended or data arrived between the two calls.
	s.arrived = queued(fd)
	return true
}

// readable reports whether a read would return at once, with data, the end of
// the stream, or an error. A failed poll counts as readable, so that the read
// reports the reason.
func readable(fd uintptr) bool {
	fds := [1]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds[:], 0)
	return n != 0 || err != nil
}

// queued returns how many bytes can be read from a TCP socket right now. On
// failure it returns zero, which leads to a read that reports the reason.
func queued(fd uintptr) int {
	n, err := unix.IoctlGetInt(int(fd), unix.SIOCINQ)
	if err != nil {
		return 0
	}
	return n
}
