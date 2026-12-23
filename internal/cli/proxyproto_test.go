package cli

import (
	"strings"
	"testing"

	"github.com/devarashs/sluice/internal/config"
	"github.com/devarashs/sluice/internal/reverse"
	"github.com/devarashs/sluice/internal/tlsrelay"
)

// TestProxyProtocolIsRefusedWhereItIsNotSent keeps the setting from being
// accepted and ignored in a mode that does not send the header.
func TestProxyProtocolIsRefusedWhereItIsNotSent(t *testing.T) {
	raw := []byte(`{"proxyProtocol": "v2"}`)
	load := map[string]func() error{
		"tls entry":      func() error { _, err := config.Decode(raw, (*tlsrelay.EntryConfig).Validate); return err },
		"reverse server": func() error { _, err := config.Decode(raw, (*reverse.ServerConfig).Validate); return err },
		"reverse client": func() error { _, err := config.Decode(raw, (*reverse.ClientConfig).Validate); return err },
	}
	for mode, decode := range load {
		if err := decode(); err == nil || !strings.Contains(err.Error(), "proxyProtocol") {
			t.Errorf("%s: err = %v, want proxyProtocol refused", mode, err)
		}
	}
}
