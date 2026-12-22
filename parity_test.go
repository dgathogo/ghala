package ghala_test

import (
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	"ghala.dev"
	"ghala.dev/inspect"
	"ghala.dev/internal/db"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

func TestDTOFieldParity(t *testing.T) {
	pairs := []struct {
		name     string
		internal reflect.Type
		public   reflect.Type
		wantPkg  string
		allow    map[string]bool
	}{
		{
			name:     "PagerStats",
			internal: reflect.TypeFor[pager.Stats](),
			public:   reflect.TypeFor[ghala.PagerStats](),
		},
		{
			name:     "CheckpointResult",
			internal: reflect.TypeFor[pager.CheckpointResult](),
			public:   reflect.TypeFor[ghala.CheckpointResult](),
		},
		{
			name:     "VerifyReport",
			internal: reflect.TypeFor[db.VerifyReport](),
			public:   reflect.TypeFor[ghala.VerifyReport](),
		},
		{
			name:     "Stats",
			internal: reflect.TypeFor[db.Stats](),
			public:   reflect.TypeFor[ghala.Stats](),
		},
		{
			name:     "ActiveReaderInfo",
			internal: reflect.TypeFor[pager.ActiveReaderInfo](),
			public:   reflect.TypeFor[ghala.ActiveReaderInfo](),
		},
		{
			name:     "SlowQueryEntry",
			internal: reflect.TypeFor[db.SlowQueryEntry](),
			public:   reflect.TypeFor[ghala.SlowQueryEntry](),
		},
		{
			name:     "TraceHooks",
			internal: reflect.TypeFor[db.TraceHooks](),
			public:   reflect.TypeFor[ghala.TraceHooks](),
		},
		{
			name:     "HeaderReport",
			internal: reflect.TypeFor[pager.HeaderInspectReport](),
			public:   reflect.TypeFor[inspect.HeaderReport](),
			wantPkg:  "ghala.dev/inspect",
		},
		{
			name:     "Superblock",
			internal: reflect.TypeFor[page.SuperblockInspect](),
			public:   reflect.TypeFor[inspect.Superblock](),
			wantPkg:  "ghala.dev/inspect",
			allow:    map[string]bool{"RawPrefix": true},
		},
	}

	for _, pair := range pairs {
		t.Run(pair.name, func(t *testing.T) {
			wantPkg := pair.wantPkg
			if wantPkg == "" {
				wantPkg = "ghala.dev"
			}
			if pair.public.PkgPath() != wantPkg {
				t.Fatalf("%s public PkgPath = %q, want %s", pair.name, pair.public.PkgPath(), wantPkg)
			}
			for f := range pair.internal.Fields() {
				if !f.IsExported() || pair.allow[f.Name] {
					continue
				}
				if _, ok := pair.public.FieldByName(f.Name); !ok {
					t.Fatalf(
						"%s.%s missing from public %s.%s",
						pair.internal.Name(), f.Name, wantPkg, pair.public.Name(),
					)
				}
			}
			for f := range pair.public.Fields() {
				if !f.IsExported() {
					continue
				}
				if _, ok := pair.internal.FieldByName(f.Name); !ok {
					t.Fatalf(
						"%s.%s.%s has no corresponding field on %s",
						wantPkg, pair.public.Name(), f.Name, pair.internal.Name(),
					)
				}
			}
		})
	}
}

func TestParseDurabilityModeAndCheckpointResult(t *testing.T) {
	mode, err := ghala.ParseDurabilityMode("power-loss")
	if err != nil || mode != ghala.DurabilityPowerLoss {
		t.Fatalf("ParseDurabilityMode = (%v, %v), want DurabilityPowerLoss", mode, err)
	}
	if _, err := ghala.ParseDurabilityMode("invalid"); !errors.Is(err, ghala.ErrInvalidArgument) {
		t.Fatalf("ParseDurabilityMode(invalid) = %v, want ErrInvalidArgument", err)
	}

	// Verify CheckpointResult exposes BlockedByReaderLSN, WALResetBytes, and SyncDuration.
	d, err := ghala.Open(filepath.Join(t.TempDir(), "ckpt.ghala"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = d.Close() }()
	if _, err := d.Exec(t.Context(), `create table t { id = int primary_key }; insert t [{ id = 1 }]`); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	res, err := d.Checkpoint(t.Context(), ghala.CheckpointRestart)
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if !res.WALReset || res.WALResetBytes <= 0 || res.BlockedByReaderLSN != 0 {
		t.Fatalf("unexpected CheckpointResult: %+v", res)
	}
	_ = res.SyncDuration
}
