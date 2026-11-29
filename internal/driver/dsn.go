package driver

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/dgathogo/zenithdb/internal/engine"
)

// Config represents parsed database configuration options from a DSN.
type Config struct {
	Path string

	// BusyTimeout bounds how long a writer waits for the database's exclusive
	// write gate before failing. Zero means the engine default (5s).
	BusyTimeout time.Duration

	// Durability selects how strongly a commit is persisted before it returns.
	// Zero means the engine default (engine.DurabilityProcessCrash).
	Durability engine.Durability
}

// ErrUnsupportedDSNOption is returned when a DSN carries an unknown or
// malformed query option. A ZenithDB DSN is a filesystem path or ":memory:",
// optionally with busy_timeout or durability; anything else is rejected rather
// than silently ignored.
var ErrUnsupportedDSNOption = errors.New("dsn query options are not supported")

// ParseDSN parses a connection string into a Config. The DSN is a filesystem
// path or ":memory:", optionally followed by a query component. Supported
// options are busy_timeout, whose value is a Go duration (e.g. "5000ms") or a
// bare integer interpreted as milliseconds, and durability, one of
// "process-crash", "os-crash", or "power-loss". Surrounding whitespace is
// trimmed.
func ParseDSN(dsn string) (*Config, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return nil, errors.New("dsn cannot be empty")
	}

	path, query, hasQuery := strings.Cut(trimmed, "?")
	if path == "" {
		return nil, errors.New("dsn cannot be empty")
	}
	cfg := &Config{Path: path}

	if !hasQuery {
		return cfg, nil
	}
	if query == "" {
		return nil, ErrUnsupportedDSNOption
	}
	for param := range strings.SplitSeq(query, "&") {
		key, value, ok := strings.Cut(param, "=")
		if !ok || key == "" || value == "" {
			return nil, ErrUnsupportedDSNOption
		}
		switch key {
		case "busy_timeout":
			d, err := parseBusyTimeout(value)
			if err != nil {
				return nil, ErrUnsupportedDSNOption
			}
			cfg.BusyTimeout = d
		case "durability":
			d, err := parseDurability(value)
			if err != nil {
				return nil, ErrUnsupportedDSNOption
			}
			cfg.Durability = d
		default:
			return nil, ErrUnsupportedDSNOption
		}
	}
	return cfg, nil
}

// parseDurability maps a DSN value to a durability mode.
func parseDurability(value string) (engine.Durability, error) {
	switch value {
	case "process-crash":
		return engine.DurabilityProcessCrash, nil
	case "os-crash":
		return engine.DurabilityOSCrash, nil
	case "power-loss":
		return engine.DurabilityPowerLoss, nil
	default:
		return 0, errors.New("invalid durability")
	}
}

// parseBusyTimeout accepts a Go duration string ("5000ms", "2s") or a bare
// non-negative integer interpreted as milliseconds.
func parseBusyTimeout(value string) (time.Duration, error) {
	if d, err := time.ParseDuration(value); err == nil {
		if d < 0 {
			return 0, errors.New("negative busy timeout")
		}
		return d, nil
	}
	ms, err := strconv.ParseInt(value, 10, 64)
	if err != nil || ms < 0 {
		return 0, errors.New("invalid busy timeout")
	}
	return time.Duration(ms) * time.Millisecond, nil
}
