package reverse

import (
	"bytes"
	"io"
	"log/slog"
	"time"

	"github.com/hashicorp/yamux"

	"github.com/devarashs/sluice/internal/config"
)

// logWriter routes yamux's line-oriented internal logging into slog at debug
// level, so it lands in the same place and format as everything else and does
// not go to stderr on its own.
type logWriter struct {
	logger *slog.Logger
}

func (w logWriter) Write(p []byte) (int, error) {
	w.logger.Debug("yamux", "detail", string(bytes.TrimRight(p, "\n")))
	return len(p), nil
}

// yamux tuning shared by both ends of a session. Keepalive detects a peer that has
// gone away without a FIN so a dead session does not linger.
const (
	sessionKeepAlive    = 30 * time.Second
	sessionWriteTimeout = 15 * time.Second
	// sessionStreamCloseTimeout is how long the peer has to finish a stream
	// this end has closed before it is reset. It lets the peer deliver what it
	// already received, and bounds how long it goes on sending to nobody.
	sessionStreamCloseTimeout = 10 * time.Second
)

// Bounds on streamWindow. The window is how much one tunnelled connection may
// have in flight, so it caps that connection's throughput at window / RTT, and
// it is also how much this end may have to hold in memory for a connection
// whose local reader is slow. The minimum is the window every yamux stream
// starts with, which cannot be lowered.
const (
	DefaultStreamWindow = config.MiB
	MinStreamWindow     = 256 * config.KiB
	MaxStreamWindow     = 64 * config.MiB
)

// validateStreamWindow applies the default and checks the bounds.
func validateStreamWindow(window *config.ByteSize) error {
	if *window == 0 {
		*window = DefaultStreamWindow
	}
	if *window < MinStreamWindow || *window > MaxStreamWindow {
		return config.Invalid("streamWindow", "%s is outside %s to %s", *window, MinStreamWindow, MaxStreamWindow)
	}
	return nil
}

// sessionConfig builds the yamux configuration, sending yamux's own logging
// to the same place as the rest of the process rather than the default
// stderr writer.
func sessionConfig(logOutput io.Writer, window config.ByteSize) *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = sessionKeepAlive
	cfg.ConnectionWriteTimeout = sessionWriteTimeout
	cfg.MaxStreamWindowSize = uint32(window)
	cfg.StreamCloseTimeout = sessionStreamCloseTimeout
	// Off, because the library never acknowledges a stream whose FIN arrives
	// before it is accepted, and would then end the whole session while the
	// reply to such a request is still on its way. Keepalive finds dead peers.
	cfg.StreamOpenTimeout = 0
	cfg.LogOutput = logOutput
	cfg.Logger = nil
	return cfg
}
