package driver

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
)

// Config represents parsed database configuration options from a DSN.
type Config struct {
	Path      string
	CacheSize int
	ReadOnly  bool
}

// ParseDSN parses a connection string into a Config.
func ParseDSN(dsn string) (*Config, error) {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return nil, errors.New("dsn cannot be empty")
	}

	cfg := &Config{
		Path:      trimmed,
		CacheSize: 1000,
		ReadOnly:  false,
	}

	parts := strings.SplitN(trimmed, "?", 2)
	cfg.Path = parts[0]
	if len(parts) == 1 {
		return cfg, nil
	}

	values, err := url.ParseQuery(parts[1])
	if err != nil {
		return nil, err
	}

	if cacheVal := values.Get("cache"); cacheVal != "" {
		if c, err := strconv.Atoi(cacheVal); err == nil && c > 0 {
			cfg.CacheSize = c
		}
	}

	if roVal := values.Get("readonly"); roVal != "" {
		if ro, err := strconv.ParseBool(roVal); err == nil {
			cfg.ReadOnly = ro
		}
	}

	return cfg, nil
}
