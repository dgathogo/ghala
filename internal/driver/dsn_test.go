package driver

import (
	"errors"
	"testing"
)

// Contract tests for the DSN parser. A ZenithDB DSN is a filesystem path or
// ":memory:". The engine supports no query options, so a DSN carrying a query
// component is rejected rather than silently ignored — a caller must never be
// left believing an unsupported option took effect.

func TestParseDSN_PathAndMemory(t *testing.T) {
	tests := []struct {
		name     string
		dsn      string
		wantPath string
	}{
		{name: "absolute path", dsn: "/path/to/data.zdb", wantPath: "/path/to/data.zdb"},
		{name: "relative path", dsn: "data.zdb", wantPath: "data.zdb"},
		{name: "memory", dsn: ":memory:", wantPath: ":memory:"},
		{name: "surrounding whitespace trimmed", dsn: "  data.zdb  ", wantPath: "data.zdb"},
		{name: "path containing spaces", dsn: "/tmp/my data.zdb", wantPath: "/tmp/my data.zdb"},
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
	for _, dsn := range []string{"", "   ", "\t\n"} {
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
	// Every DSN with a query component is rejected: the engine supports no
	// query options, and silently ignoring one would mislead the caller.
	dsns := []string{
		"data.zdb?foo=bar",
		"data.zdb?x=1&y=2",
		"data.zdb?",
		":memory:?foo=1",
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

// TestDriverOpen_RejectsQueryOptions pins that the driver surfaces the parser's
// rejection instead of opening a database under a mangled path.
func TestDriverOpen_RejectsQueryOptions(t *testing.T) {
	d := &Driver{}
	if _, err := d.Open("data.zdb?foo=bar"); !errors.Is(err, ErrUnsupportedDSNOption) {
		t.Fatalf("Driver.Open error = %v, want ErrUnsupportedDSNOption", err)
	}
}
