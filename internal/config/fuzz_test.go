package config

import (
	"encoding/json"
	"errors"
	"testing"
)

// FuzzDecode feeds arbitrary bytes to the config loader. Whatever an operator's
// file holds, it must yield a config that validated or an error with a message,
// and anything it accepts must be one JSON value.
func FuzzDecode(f *testing.F) {
	for _, seed := range []string{
		`{"listenAddr": ":8080", "targetAddr": "10.0.0.5:443", "idleTimeout": "1m30s", "bufferSize": "64KiB", "limits": {"maxConnections": 1000}}`,
		`{"listenAddr": "[::1]:0", "targetAddr": "host:1", "bufferSize": 4096}`,
		`{"listenAdr": ":8080"}`,
		`{"idleTimeout": 30}`,
		`{"bufferSize": "1.5GiB"}`,
		`{} {}`,
		"{\n\"listenAddr\":",
		`null`,
		``,
	} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		cfg, err := Decode(raw, validateSample)
		if err != nil {
			if cfg != nil {
				t.Fatalf("returned a config together with error %v", err)
			}
			if err.Error() == "" {
				t.Fatal("error has no message")
			}
			var fieldErr *FieldError
			if errors.As(err, &fieldErr) && fieldErr.Field == "" {
				t.Fatalf("field error names no field: %v", err)
			}
			return
		}
		if !json.Valid(raw) {
			t.Fatalf("accepted invalid JSON %q", raw)
		}
		if err := validateSample(cfg); err != nil {
			t.Fatalf("accepted a config that does not validate: %v", err)
		}
	})
}
