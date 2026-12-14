package ghala

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"testing"
	"testing/fstest"
	"time"
)

func TestWithOptionsReflectionParity(t *testing.T) {
	cfg, err := buildDBOptions([]Option{
		WithFS(fstest.MapFS{}),
		WithReadOnly(true),
		WithNoCreate(true),
		WithEncryption(bytes.Repeat([]byte{0x22}, 32)),
		WithReservedBytes(32),
		WithCacheSize(64 << 10),
		WithWorkMem(32 << 10),
		WithMaxValueBytes(4096),
		WithMaxWALSize(1 << 20),
		WithDurability(DurabilityPowerLoss),
		WithAutoCheckpoint(100),
		WithBusyTimeout(2 * time.Second),
		WithPlanCacheSize(16),
		WithTraceHooks(TraceHooks{
			OnQueryStart: func(ctx context.Context, _ QueryStartInfo) context.Context { return ctx },
		}),
		WithLogger(slog.New(slog.DiscardHandler)),
		WithNow(time.Now),
		WithTrackReaderStacks(true),
		WithSlowQueryLog(5*time.Millisecond, 16),
	})
	if err != nil {
		t.Fatalf("buildDBOptions: %v", err)
	}

	// Verify paired boolean flags are also configurable.
	cfgPairs, err := buildDBOptions([]Option{
		WithUnlimitedWorkMem(),
		WithAutoCheckpoint(0),
		WithBusyTimeout(0),
	})
	if err != nil {
		t.Fatalf("buildDBOptions pairs: %v", err)
	}

	internalOnly := map[string]bool{
		"FS": true, // internal vfs.FS used in tests; public uses WithFS(fs.FS) -> EmbedFS
	}
	val := reflect.ValueOf(cfg)
	pairVal := reflect.ValueOf(cfgPairs)
	typ := val.Type()
	for i := range typ.NumField() {
		f := typ.Field(i)
		if internalOnly[f.Name] {
			continue
		}
		if val.Field(i).IsZero() && pairVal.Field(i).IsZero() {
			t.Fatalf("db.Options.%s is not populated by any ghala.With* Option", f.Name)
		}
	}
}
