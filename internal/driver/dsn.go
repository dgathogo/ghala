package driver

import (
	"encoding/hex"
	"fmt"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ghala.dev/internal/db"
)

// ParseDSN splits a database path or DSN query string into a clean path and db.Options.
func ParseDSN(dsn string) (cleanPath string, opts db.Options, err error) {
	var parsedKey []byte
	defer func() {
		if err != nil {
			clear(parsedKey)
			clear(opts.EncryptionKey)
			opts.EncryptionKey = nil
		}
	}()

	if dsn == "" {
		return "", db.Options{}, fmt.Errorf("%w: empty DSN", db.ErrInvalidArgument)
	}
	var rawQuery string
	var hasQuery bool
	cleanPath, rawQuery, hasQuery = strings.Cut(dsn, "?")
	if cleanPath == "" {
		return "", db.Options{}, fmt.Errorf("%w: empty database path", db.ErrInvalidArgument)
	}
	if !hasQuery || rawQuery == "" {
		return cleanPath, opts, nil
	}

	q, qerr := url.ParseQuery(rawQuery)
	if qerr != nil {
		return "", db.Options{}, fmt.Errorf("%w: invalid DSN query: %w", db.ErrInvalidArgument, qerr)
	}

	for _, k := range slices.Sorted(maps.Keys(q)) {
		vals := q[k]
		if len(vals) != 1 || vals[0] == "" {
			return "", db.Options{}, fmt.Errorf(
				"%w: DSN parameter %q requires a single non-empty value",
				db.ErrInvalidArgument,
				k,
			)
		}
		v := vals[0]
		switch k {
		case "read_only":
			b, perr := strconv.ParseBool(v)
			if perr != nil {
				return "", db.Options{}, fmt.Errorf("%w: invalid read_only %q: %w", db.ErrInvalidArgument, v, perr)
			}
			opts.ReadOnly = b
		case "no_create":
			b, perr := strconv.ParseBool(v)
			if perr != nil {
				return "", db.Options{}, fmt.Errorf("%w: invalid no_create %q: %w", db.ErrInvalidArgument, v, perr)
			}
			opts.NoCreate = b
		case "durability":
			mode, perr := db.ParseDurabilityMode(v)
			if perr != nil {
				return "", db.Options{}, perr
			}
			opts.Durability = mode
		case "busy_timeout":
			if perr := parseBusyTimeout(v, &opts); perr != nil {
				return "", db.Options{}, perr
			}
		case "cache_size":
			n, perr := parseNonNegInt64(k, v)
			if perr != nil {
				return "", db.Options{}, perr
			}
			opts.CacheSizeBytes = n
		case "work_mem":
			if strings.EqualFold(v, "unlimited") {
				opts.UnlimitedWorkMem = true
				opts.WorkMemBytes = 0
				continue
			}
			n, perr := parseNonNegInt64(k, v)
			if perr != nil {
				return "", db.Options{}, perr
			}
			opts.WorkMemBytes = n
		case "max_wal_size":
			n, perr := parseNonNegInt64(k, v)
			if perr != nil {
				return "", db.Options{}, perr
			}
			opts.MaxWALSizeBytes = n
		case "max_value_bytes":
			u, perr := strconv.ParseUint(v, 10, 32)
			if perr != nil || u > math.MaxInt32 {
				return "", db.Options{}, fmt.Errorf("%w: invalid max_value_bytes %q", db.ErrInvalidArgument, v)
			}
			opts.MaxValueBytes = uint32(u)
		case "auto_checkpoint":
			u, perr := strconv.ParseUint(v, 10, 32)
			if perr != nil {
				return "", db.Options{}, fmt.Errorf(
					"%w: invalid auto_checkpoint %q: %w",
					db.ErrInvalidArgument,
					v,
					perr,
				)
			}
			opts.AutoCheckpointPages = uint32(u)
			if u == 0 {
				opts.DisableAutoCheckpoint = true
			}
		case "plan_cache_size":
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 0 {
				return "", db.Options{}, fmt.Errorf("%w: invalid plan_cache_size %q", db.ErrInvalidArgument, v)
			}
			if n == 0 {
				opts.PlanCacheSize = -1
			} else {
				opts.PlanCacheSize = n
			}
		case "reserved_bytes":
			u, perr := strconv.ParseUint(v, 10, 16)
			if perr != nil {
				return "", db.Options{}, fmt.Errorf("%w: invalid reserved_bytes %q: %w", db.ErrInvalidArgument, v, perr)
			}
			opts.ReservedBytes = uint16(u)
		case "track_reader_stacks":
			b, perr := strconv.ParseBool(v)
			if perr != nil {
				return "", db.Options{}, fmt.Errorf(
					"%w: invalid track_reader_stacks %q: %w",
					db.ErrInvalidArgument,
					v,
					perr,
				)
			}
			opts.TrackReaderStacks = b
		case "slow_query_threshold":
			d, perr := time.ParseDuration(v)
			if perr != nil || d < 0 {
				return "", db.Options{}, fmt.Errorf("%w: invalid slow_query_threshold %q", db.ErrInvalidArgument, v)
			}
			opts.SlowQueryThreshold = d
		case "slow_query_capacity":
			n, perr := strconv.Atoi(v)
			if perr != nil || n < 0 || n > db.MaxSlowQueryLogCapacity {
				return "", db.Options{}, fmt.Errorf("%w: invalid slow_query_capacity %q", db.ErrInvalidArgument, v)
			}
			opts.SlowQueryCapacity = n
		case "encryption_key":
			key, kerr := hex.DecodeString(v)
			if kerr != nil || len(key) != 32 {
				clear(key)
				return "", db.Options{}, fmt.Errorf("%w: %s must be 64 hex characters (32 bytes)", db.ErrInvalidKey, k)
			}
			parsedKey = key
			opts.EncryptionKey = key
		default:
			return "", db.Options{}, fmt.Errorf("%w: unknown DSN option %q", db.ErrInvalidArgument, k)
		}
	}

	return cleanPath, opts, nil
}

func parseBusyTimeout(v string, opts *db.Options) error {
	d, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("%w: invalid busy_timeout %q: %w", db.ErrInvalidArgument, v, err)
	}
	if d < 0 {
		return fmt.Errorf("%w: negative busy_timeout %q", db.ErrInvalidArgument, v)
	}
	if d == 0 {
		opts.NoBusyTimeout = true
		opts.BusyTimeout = 0
	} else {
		opts.NoBusyTimeout = false
		opts.BusyTimeout = d
	}
	return nil
}

func parseNonNegInt64(name, v string) (int64, error) {
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%w: invalid %s %q: %w", db.ErrInvalidArgument, name, v, err)
	}
	if n < 0 {
		return 0, fmt.Errorf("%w: negative %s %q", db.ErrInvalidArgument, name, v)
	}
	return n, nil
}
