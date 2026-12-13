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

	var (
		seenKey                  bool
		hasMode                  bool
		modeReadOnly             bool
		hasReadOnly              bool
		readOnlyVal              bool
		hasAutoCheckpoint        bool
		autoCheckpointVal        uint32
		hasDisableAutoCheckpoint bool
		disableAutoCheckpointVal bool
	)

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
		case "mode":
			hasMode = true
			switch v {
			case "rw":
				modeReadOnly = false
				opts.ReadOnly = false
			case "ro":
				modeReadOnly = true
				opts.ReadOnly = true
			default:
				return "", db.Options{}, fmt.Errorf("%w: invalid mode %q", db.ErrInvalidArgument, v)
			}
		case "read_only":
			b, perr := strconv.ParseBool(v)
			if perr != nil {
				return "", db.Options{}, fmt.Errorf("%w: invalid read_only %q: %w", db.ErrInvalidArgument, v, perr)
			}
			hasReadOnly = true
			readOnlyVal = b
			opts.ReadOnly = b
		case "no_create":
			b, perr := strconv.ParseBool(v)
			if perr != nil {
				return "", db.Options{}, fmt.Errorf("%w: invalid no_create %q: %w", db.ErrInvalidArgument, v, perr)
			}
			opts.NoCreate = b
		case "durability":
			switch v {
			case "process-crash":
				opts.Durability = 0
			case "os-crash":
				opts.Durability = 1
			case "power-loss":
				opts.Durability = 2
			default:
				return "", db.Options{}, fmt.Errorf("%w: invalid durability %q", db.ErrInvalidArgument, v)
			}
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
			hasAutoCheckpoint = true
			autoCheckpointVal = uint32(u)
			opts.AutoCheckpointPages = autoCheckpointVal
			if autoCheckpointVal == 0 {
				opts.DisableAutoCheckpoint = true
			}
		case "disable_auto_checkpoint":
			b, perr := strconv.ParseBool(v)
			if perr != nil {
				return "", db.Options{}, fmt.Errorf(
					"%w: invalid disable_auto_checkpoint %q: %w",
					db.ErrInvalidArgument,
					v,
					perr,
				)
			}
			hasDisableAutoCheckpoint = true
			disableAutoCheckpointVal = b
			opts.DisableAutoCheckpoint = b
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
		case "encryption_key", "key_hex":
			if seenKey {
				return "", db.Options{}, fmt.Errorf("%w: duplicate encryption key parameter", db.ErrInvalidArgument)
			}
			seenKey = true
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

	if hasMode && hasReadOnly && modeReadOnly != readOnlyVal {
		return "", db.Options{}, fmt.Errorf(
			"%w: conflicting mode (read_only=%v) and read_only=%v",
			db.ErrInvalidArgument,
			modeReadOnly,
			readOnlyVal,
		)
	}
	if hasAutoCheckpoint && hasDisableAutoCheckpoint {
		if (autoCheckpointVal == 0 && !disableAutoCheckpointVal) ||
			(autoCheckpointVal > 0 && disableAutoCheckpointVal) {
			return "", db.Options{}, fmt.Errorf(
				"%w: conflicting auto_checkpoint=%d and disable_auto_checkpoint=%v",
				db.ErrInvalidArgument,
				autoCheckpointVal,
				disableAutoCheckpointVal,
			)
		}
	}
	return cleanPath, opts, nil
}

func parseBusyTimeout(v string, opts *db.Options) error {
	if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
		if ms < 0 {
			return fmt.Errorf("%w: negative busy_timeout %q", db.ErrInvalidArgument, v)
		}
		if ms > math.MaxInt64/int64(time.Millisecond) {
			return fmt.Errorf("%w: busy_timeout %q overflows time.Duration", db.ErrInvalidArgument, v)
		}
		if ms == 0 {
			opts.NoBusyTimeout = true
			opts.BusyTimeout = 0
		} else {
			opts.NoBusyTimeout = false
			opts.BusyTimeout = time.Duration(ms) * time.Millisecond
		}
		return nil
	}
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
