package ghala

import (
	"bytes"
	"fmt"
	"io/fs"
	"log/slog"
	"time"

	"ghala.dev/internal/db"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/record"
)

// Option configures Open, OpenWithContext, OpenReaderAt, and VerifyFile.
type Option interface {
	apply(*db.Options) error
}

type optionFunc func(*db.Options) error

func (f optionFunc) apply(cfg *db.Options) error {
	return f(cfg)
}

func applyOptions(cfg *db.Options, opts []Option) error {
	for _, opt := range opts {
		if opt == nil {
			continue
		}
		prevKey := cfg.EncryptionKey
		if err := opt.apply(cfg); err != nil {
			clear(prevKey)
			return err
		}
		if len(prevKey) > 0 && (len(cfg.EncryptionKey) == 0 || &prevKey[0] != &cfg.EncryptionKey[0]) {
			clear(prevKey)
		}
	}
	return nil
}

func buildDBOptions(opts []Option) (db.Options, error) {
	var cfg db.Options
	if err := applyOptions(&cfg, opts); err != nil {
		return db.Options{}, err
	}
	return cfg, nil
}

// ParseDurabilityMode parses a durability mode name ("process-crash", "os-crash", or "power-loss").
func ParseDurabilityMode(s string) (DurabilityMode, error) {
	mode, err := db.ParseDurabilityMode(s)
	if err != nil {
		return 0, err
	}
	return DurabilityMode(mode), nil
}

// WithDurability sets the WAL commit durability mode.
func WithDurability(mode DurabilityMode) Option {
	return optionFunc(func(cfg *db.Options) error {
		if !mode.Valid() {
			return fmt.Errorf("%w: invalid durability mode %d", ErrInvalidArgument, mode)
		}
		cfg.Durability = pager.DurabilityMode(mode)
		return nil
	})
}

// WithCacheSize sets the buffer pool byte budget.
func WithCacheSize(bytes int64) Option {
	return optionFunc(func(cfg *db.Options) error {
		if bytes < 0 {
			return fmt.Errorf("%w: negative cache size %d", ErrInvalidArgument, bytes)
		}
		cfg.CacheSizeBytes = bytes
		return nil
	})
}

// WithWorkMem sets the per-query operator working memory limit in bytes.
func WithWorkMem(bytes int64) Option {
	return optionFunc(func(cfg *db.Options) error {
		if bytes < 0 {
			return fmt.Errorf("%w: negative work memory %d", ErrInvalidArgument, bytes)
		}
		cfg.WorkMemBytes = bytes
		return nil
	})
}

// WithUnlimitedWorkMem disables the per-query operator working memory cap.
func WithUnlimitedWorkMem() Option {
	return optionFunc(func(cfg *db.Options) error {
		cfg.UnlimitedWorkMem = true
		return nil
	})
}

// WithMaxWALSize sets the maximum WAL byte size before write backpressure.
func WithMaxWALSize(bytes int64) Option {
	return optionFunc(func(cfg *db.Options) error {
		if bytes < 0 {
			return fmt.Errorf("%w: negative max WAL size %d", ErrInvalidArgument, bytes)
		}
		cfg.MaxWALSizeBytes = bytes
		return nil
	})
}

// WithMaxValueBytes sets the maximum TOASTed value size in bytes.
func WithMaxValueBytes(bytes uint32) Option {
	return optionFunc(func(cfg *db.Options) error {
		if bytes > record.MaxAllowedValueBytes {
			return fmt.Errorf(
				"%w: max value bytes %d exceeds %d",
				ErrInvalidArgument,
				bytes,
				record.MaxAllowedValueBytes,
			)
		}
		cfg.MaxValueBytes = bytes
		return nil
	})
}

// WithBusyTimeout sets how long writes wait on lock contention (0 disables waiting).
func WithBusyTimeout(d time.Duration) Option {
	return optionFunc(func(cfg *db.Options) error {
		if d < 0 {
			return fmt.Errorf("%w: negative busy timeout %s", ErrInvalidArgument, d)
		}
		if d == 0 {
			cfg.NoBusyTimeout = true
			cfg.BusyTimeout = 0
		} else {
			cfg.NoBusyTimeout = false
			cfg.BusyTimeout = d
		}
		return nil
	})
}

// WithAutoCheckpoint sets the WAL frame threshold that triggers background checkpointing.
// Passing 0 disables background auto-checkpointing.
func WithAutoCheckpoint(pages uint32) Option {
	return optionFunc(func(cfg *db.Options) error {
		cfg.AutoCheckpointPages = pages
		cfg.DisableAutoCheckpoint = pages == 0
		return nil
	})
}

// WithReadOnly opens the database in strictly read-only mode.
func WithReadOnly(readOnly bool) Option {
	return optionFunc(func(cfg *db.Options) error {
		cfg.ReadOnly = readOnly
		return nil
	})
}

// WithNoCreate requires the database file to already exist instead of creating it.
func WithNoCreate(noCreate bool) Option {
	return optionFunc(func(cfg *db.Options) error {
		cfg.NoCreate = noCreate
		return nil
	})
}

// WithFS mounts a read-only io/fs.FS (such as embed.FS) as the database filesystem.
func WithFS(fsys fs.FS) Option {
	return optionFunc(func(cfg *db.Options) error {
		if fsys == nil {
			return fmt.Errorf("%w: nil fs.FS", ErrInvalidArgument)
		}
		cfg.EmbedFS = fsys
		return nil
	})
}

// WithEncryption enables AES-256-GCM page encryption using the 32-byte key.
func WithEncryption(key []byte) Option {
	if len(key) != 32 {
		return optionFunc(func(_ *db.Options) error {
			return fmt.Errorf("%w: encryption key must be 32 bytes", ErrInvalidKey)
		})
	}
	cloned := bytes.Clone(key)
	return optionFunc(func(cfg *db.Options) error {
		cfg.EncryptionKey = bytes.Clone(cloned)
		return nil
	})
}

// WithReservedBytes sets the per-page reserved byte count.
func WithReservedBytes(n uint16) Option {
	return optionFunc(func(cfg *db.Options) error {
		cfg.ReservedBytes = n
		return nil
	})
}

// WithPlanCacheSize sets the per-DB compiled query plan cache capacity (0 disables caching).
func WithPlanCacheSize(n int) Option {
	return optionFunc(func(cfg *db.Options) error {
		if n < 0 {
			return fmt.Errorf("%w: negative plan cache size %d", ErrInvalidArgument, n)
		}
		if n == 0 {
			cfg.PlanCacheSize = -1
		} else {
			cfg.PlanCacheSize = n
		}
		return nil
	})
}

// WithLogger sets the structured logger used by the database engine.
func WithLogger(logger *slog.Logger) Option {
	return optionFunc(func(cfg *db.Options) error {
		cfg.Logger = logger
		return nil
	})
}

// WithNow sets a custom clock function used for timestamps and reader age tracking.
func WithNow(fn func() time.Time) Option {
	return optionFunc(func(cfg *db.Options) error {
		cfg.Now = fn
		return nil
	})
}

// WithTrackReaderStacks enables capturing caller stack frames on ReadTx creation for ActiveReaders.
// Disabled by default (0 allocation / stack-unwind overhead when false).
func WithTrackReaderStacks(enabled bool) Option {
	return optionFunc(func(cfg *db.Options) error {
		cfg.TrackReaderStacks = enabled
		return nil
	})
}

// WithSlowQueryLog enables an opt-in bounded in-memory ring buffer capturing slow or errored
// statements. A zero capacity disables capture with zero runtime overhead.
func WithSlowQueryLog(threshold time.Duration, capacity int) Option {
	return optionFunc(func(cfg *db.Options) error {
		if threshold < 0 {
			return fmt.Errorf("%w: negative slow query threshold %s", ErrInvalidArgument, threshold)
		}
		if capacity < 0 || capacity > db.MaxSlowQueryLogCapacity {
			return fmt.Errorf(
				"%w: slow query log capacity %d must be between 0 and %d",
				ErrInvalidArgument,
				capacity,
				db.MaxSlowQueryLogCapacity,
			)
		}
		cfg.SlowQueryThreshold = threshold
		cfg.SlowQueryCapacity = capacity
		return nil
	})
}
