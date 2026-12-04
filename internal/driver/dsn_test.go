package driver

import (
	"errors"
	"testing"
	"time"

	"ghala.dev/internal/engine"
)

// Contract tests for the DSN parser. A Ghala DSN is a filesystem path or
// ":memory:", optionally carrying the busy_timeout query option. Unknown query
// options are rejected rather than silently ignored — a caller must never be
// left believing an unsupported option took effect.

func TestParseDSN_PathAndMemory(t *testing.T) {
	tests := []struct {
		name     string
		dsn      string
		wantPath string
	}{
		{name: "absolute path", dsn: "/path/to/data.ghala", wantPath: "/path/to/data.ghala"},
		{name: "relative path", dsn: "data.ghala", wantPath: "data.ghala"},
		{name: "memory", dsn: ":memory:", wantPath: ":memory:"},
		{name: "surrounding whitespace trimmed", dsn: "  data.ghala  ", wantPath: "data.ghala"},
		{name: "path containing spaces", dsn: "/tmp/my data.ghala", wantPath: "/tmp/my data.ghala"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := ParseDSN(tt.dsn)
			if err != nil {
				t.Fatalf("ParseDSN(%q) returned error: %v", tt.dsn, err)
			}
			if cfg == nil {
				t.Fatalf("ParseDSN(%q) returned nil config", tt.dsn)
			}
			if cfg.Path != tt.wantPath {
				t.Errorf("Path = %q, want %q", cfg.Path, tt.wantPath)
			}
		})
	}
}

func TestParseDSN_Empty(t *testing.T) {
	for _, dsn := range []string{"", "   ", "\t\n", "?", "?busy_timeout=0", "?durability=os-crash"} {
		cfg, err := ParseDSN(dsn)
		if err == nil {
			t.Fatalf("ParseDSN(%q) expected error, got nil", dsn)
		}
		if cfg != nil {
			t.Errorf("ParseDSN(%q) returned a config alongside error %v", dsn, err)
		}
	}
}

func TestParseDSN_RejectsQueryOptions(t *testing.T) {
	// Every DSN with an unknown query option is rejected: silently ignoring
	// one would mislead the caller.
	dsns := []string{
		"data.ghala?foo=bar",
		"data.ghala?x=1&y=2",
		"data.ghala?",
		":memory:?foo=1",
		"data.ghala?busy_timeout=abc",
		"data.ghala?busy_timeout=-1s",
	}

	for _, dsn := range dsns {
		t.Run(dsn, func(t *testing.T) {
			cfg, err := ParseDSN(dsn)
			if !errors.Is(err, ErrUnsupportedDSNOption) {
				t.Fatalf("ParseDSN(%q) error = %v, want ErrUnsupportedDSNOption", dsn, err)
			}
			if cfg != nil {
				t.Errorf("ParseDSN(%q) returned a config alongside error", dsn)
			}
		})
	}
}

func TestParseDSN_BusyTimeout(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		want time.Duration
	}{
		{name: "duration with unit", dsn: "data.ghala?busy_timeout=100ms", want: 100 * time.Millisecond},
		{name: "bare integer means milliseconds", dsn: "data.ghala?busy_timeout=250", want: 250 * time.Millisecond},
		{name: "seconds", dsn: "data.ghala?busy_timeout=2s", want: 2 * time.Second},
		{name: "memory dsn with option", dsn: ":memory:?busy_timeout=1s", want: 1 * time.Second},
		{name: "path with spaces and option", dsn: "/tmp/my data.ghala?busy_timeout=1s", want: 1 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := ParseDSN(tt.dsn)
			if err != nil {
				t.Fatalf("ParseDSN(%q) returned error: %v", tt.dsn, err)
			}
			if cfg.BusyTimeout != tt.want {
				t.Errorf("BusyTimeout = %v, want %v", cfg.BusyTimeout, tt.want)
			}
		})
	}
}

func TestParseDSN_Durability(t *testing.T) {
	tests := []struct {
		name string
		dsn  string
		want engine.Durability
	}{
		{name: "process-crash", dsn: "data.ghala?durability=process-crash", want: engine.DurabilityProcessCrash},
		{name: "os-crash", dsn: "data.ghala?durability=os-crash", want: engine.DurabilityOSCrash},
		{name: "power-loss", dsn: "data.ghala?durability=power-loss", want: engine.DurabilityPowerLoss},
		{name: "omitted means zero", dsn: "data.ghala", want: engine.DurabilityProcessCrash},
		{
			name: "combined with busy_timeout",
			dsn:  "data.ghala?busy_timeout=1s&durability=power-loss",
			want: engine.DurabilityPowerLoss,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := ParseDSN(tt.dsn)
			if err != nil {
				t.Fatalf("ParseDSN(%q) returned error: %v", tt.dsn, err)
			}
			if cfg.Durability != tt.want {
				t.Errorf("Durability = %v, want %v", cfg.Durability, tt.want)
			}
		})
	}
}

func TestParseDSN_InvalidDurability(t *testing.T) {
	if _, err := ParseDSN("data.ghala?durability=full"); !errors.Is(err, ErrUnsupportedDSNOption) {
		t.Fatalf("invalid durability error = %v, want %v", err, ErrUnsupportedDSNOption)
	}
}

func TestParseDSN_NoOptionMeansZero(t *testing.T) {
	cfg, err := ParseDSN("data.ghala")
	if err != nil {
		t.Fatalf("ParseDSN: %v", err)
	}
	if cfg.BusyTimeout != 0 {
		t.Errorf("BusyTimeout = %v, want 0 (engine default applies)", cfg.BusyTimeout)
	}
}

// TestDriverOpen_RejectsQueryOptions pins that the driver surfaces the parser's
// rejection instead of opening a database under a mangled path.
func TestDriverOpen_RejectsQueryOptions(t *testing.T) {
	d := &Driver{}
	if _, err := d.Open("data.ghala?foo=bar"); !errors.Is(err, ErrUnsupportedDSNOption) {
		t.Fatalf("Driver.Open error = %v, want ErrUnsupportedDSNOption", err)
	}
}

func TestParseDSN_BufferPoolOptions(t *testing.T) {
	cfg, err := ParseDSN("data.ghala?buffer_pool_frames=64&max_buffer_pool_frames=256")
	if err != nil {
		t.Fatalf("ParseDSN returned error: %v", err)
	}
	if cfg.BufferPoolFrames != 64 || cfg.MaxBufferPoolFrames != 256 {
		t.Fatalf("pool cfg = (%d, %d), want (64, 256)", cfg.BufferPoolFrames, cfg.MaxBufferPoolFrames)
	}

	for _, bad := range []string{
		"data.ghala?buffer_pool_frames=0",
		"data.ghala?buffer_pool_frames=-8",
		"data.ghala?buffer_pool_frames=abc",
		"data.ghala?max_buffer_pool_frames=0",
	} {
		if _, err := ParseDSN(bad); !errors.Is(err, ErrUnsupportedDSNOption) {
			t.Fatalf("ParseDSN(%q) err = %v, want ErrUnsupportedDSNOption", bad, err)
		}
	}
}

func TestParseDSN_ModeAndStagedRowLimit(t *testing.T) {
	cfg, err := ParseDSN("data.ghala?mode=ro&staged_row_limit=5000")
	if err != nil {
		t.Fatalf("ParseDSN ro: %v", err)
	}
	if !cfg.ReadOnly || cfg.StagedRowLimit != 5000 {
		t.Fatalf("got (ReadOnly=%v, StagedRowLimit=%d), want (true, 5000)", cfg.ReadOnly, cfg.StagedRowLimit)
	}

	cfgRW, err := ParseDSN("data.ghala?mode=rw")
	if err != nil {
		t.Fatalf("ParseDSN rw: %v", err)
	}
	if cfgRW.ReadOnly {
		t.Fatalf("mode=rw set ReadOnly=true")
	}

	for _, bad := range []string{
		"data.ghala?mode=xyz",
		"data.ghala?mode=",
		"data.ghala?staged_row_limit=0",
		"data.ghala?staged_row_limit=-1",
		"data.ghala?staged_row_limit=abc",
	} {
		if _, err := ParseDSN(bad); !errors.Is(err, ErrUnsupportedDSNOption) {
			t.Fatalf("ParseDSN(%q) err = %v, want ErrUnsupportedDSNOption", bad, err)
		}
	}
}
