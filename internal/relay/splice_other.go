//go:build !linux

package relay

import (
	"errors"
	"net"
)

// spliceSupported is false here: on other platforms io.Copy between two
// *net.TCPConn falls back to a per-call 32KiB allocation inside the standard
// library, which the pooled-buffer path avoids.
const spliceSupported = false

// splicer exists only so the relay compiles; canSplice is never true here.
type splicer struct{}

func newSplicer(dst, src net.Conn) (*splicer, error) { return nil, errors.ErrUnsupported }

func (*splicer) next() (int64, error) { return 0, errors.ErrUnsupported }
