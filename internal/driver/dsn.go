package driver

import (
	"errors"
	"strings"
)

// Config represents parsed database configuration options from a DSN.
type Config struct {
	Path string
}

// ErrUnsupportedDSNOption is returned when a DSN carries a query component.
// A ZenithDB DSN is a filesystem path or ":memory:"; the engine supports no
// query options, so one is rejected rather than silently ignored.
var ErrUnsupportedDSNOption = errors.New("dsn query options are not supported")

// ParseDSN parses a connection string into a Config. The DSN is a filesystem
// path or ":memory:"; surrounding whitespace is trimmed. Any query component
// (text after a '?') is rejected with ErrUnsupportedDSNOption.
func ParseDSN(dsn string) (*Config, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return nil, errors.New("dsn cannot be empty")
	}
	if strings.ContainsRune(trimmed, '?') {
		return nil, ErrUnsupportedDSNOption
	}
	return &Config{Path: trimmed}, nil
}
