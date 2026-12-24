package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/devarashs/sluice/internal/config"
	"github.com/devarashs/sluice/internal/forward"
	"github.com/devarashs/sluice/internal/reverse"
	"github.com/devarashs/sluice/internal/tlsrelay"
)

// TestExampleConfigsAreValid loads every shipped example config through the
// same strict loader and validator the real command uses, so a rename or a
// typo in an example is caught here instead of by a user. Validation is pure:
// it checks and defaults fields without binding ports or reading certificates.
func TestExampleConfigsAreValid(t *testing.T) {
	dir := filepath.Join("..", "..", "examples")
	cases := []struct {
		file     string
		validate func([]byte) error
	}{
		{"forward.json", func(b []byte) error { _, err := config.Decode(b, (*forward.Config).Validate); return err }},
		{"tls-entry.json", func(b []byte) error { _, err := config.Decode(b, (*tlsrelay.EntryConfig).Validate); return err }},
		{"tls-receiver.json", func(b []byte) error { _, err := config.Decode(b, (*tlsrelay.ReceiverConfig).Validate); return err }},
		{"reverse-server.json", func(b []byte) error { _, err := config.Decode(b, (*reverse.ServerConfig).Validate); return err }},
		{"reverse-client.json", func(b []byte) error { _, err := config.Decode(b, (*reverse.ClientConfig).Validate); return err }},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(dir, c.file))
			if err != nil {
				t.Fatalf("read %s: %v", c.file, err)
			}
			if err := c.validate(raw); err != nil {
				t.Fatalf("%s failed to validate: %v", c.file, err)
			}
		})
	}
}

// TestExampleConfigsUseDistinctAdminAddresses keeps the examples usable side
// by side on one host: an instance that cannot bind its admin address does
// not start.
func TestExampleConfigsUseDistinctAdminAddresses(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "examples", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) < 5 {
		t.Fatalf("found %d example configs, want one per mode", len(files))
	}
	usedBy := make(map[string]string)
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var cfg struct {
			Admin struct {
				ListenAddr string `json:"listenAddr"`
			} `json:"admin"`
		}
		if err := json.Unmarshal(raw, &cfg); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if other, taken := usedBy[cfg.Admin.ListenAddr]; taken {
			t.Errorf("%s and %s both use admin address %q", other, file, cfg.Admin.ListenAddr)
		}
		usedBy[cfg.Admin.ListenAddr] = file
	}
}
