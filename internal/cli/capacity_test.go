package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"github.com/devarashs/sluice/internal/process"
)

// TestUnitFileLimitCoversForwardExample keeps the shipped unit and the shipped
// forward config consistent: the configured cap must fit in the unit's
// descriptor limit, or connections fail before the cap is reached.
func TestUnitFileLimitCoversForwardExample(t *testing.T) {
	examples := filepath.Join("..", "..", "examples")
	unit, err := os.ReadFile(filepath.Join(examples, "sluice@.service"))
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`(?m)^LimitNOFILE=(\d+)$`).FindSubmatch(unit)
	if match == nil {
		t.Fatal("the unit does not set LimitNOFILE")
	}
	limit, err := strconv.Atoi(string(match[1]))
	if err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(examples, "forward.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Limits struct {
			MaxConnections int `json:"maxConnections"`
		} `json:"limits"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if needed := cfg.Limits.MaxConnections * process.DescriptorsPerBusyForward; needed >= limit {
		t.Errorf("forward.json allows %d connections, which need %d descriptors when busy; the unit allows %d", cfg.Limits.MaxConnections, needed, limit)
	}
}
