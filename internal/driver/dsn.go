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

	// BufferPoolFrames sets the initial/base buffer-pool capacity in frames.
	// Zero selects the engine default.
	BufferPoolFrames int

	// MaxBufferPoolFrames caps transient buffer-pool growth in frames.
	// Zero selects the engine default.
	MaxBufferPoolFrames int
}

// ErrUnsupportedDSNOption is returned when a DSN carries an unknown or
// malformed query option. A ZenithDB DSN is a filesystem path or ":memory:",
// optionally with busy_timeout, durability, buffer_pool_frames, or
// max_buffer_pool_frames; anything else is rejected rather than silently
// ignored.
var ErrUnsupportedDSNOption = errors.New("dsn query options are not supported")

// ParseDSN parses a connection string into a Config. The DSN is a filesystem
// path or ":memory:", optionally followed by a query component. Supported
// options are busy_timeout, durability, buffer_pool_frames, and
// max_buffer_pool_frames. Surrounding whitespace is trimmed.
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
		case "buffer_pool_frames":
			n, err := parsePositiveInt(value)
			if err != nil {
				return nil, ErrUnsupportedDSNOption
			}
			cfg.BufferPoolFrames = n
		case "max_buffer_pool_frames":
			n, err := parsePositiveInt(value)
			if err != nil {
				return nil, ErrUnsupportedDSNOption
			}
			cfg.MaxBufferPoolFrames = n
		default:
			return nil, ErrUnsupportedDSNOption
		}
	}
	return cfg, nil
}

// parsePositiveInt accepts a strictly positive base-10 integer.
func parsePositiveInt(value string) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return 0, errors.New("expected positive integer")
	}
	return n, nil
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
