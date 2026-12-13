package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSuiteFlagsFilterProfileAndReport(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()

	t.Run("matchesFilter", func(t *testing.T) {
		if !matchesFilter("pk_point", kLookup.String(), "") {
			t.Fatal("empty filter should match")
		}
		if !matchesFilter("pk_point", kLookup.String(), "POINT") {
			t.Fatal("expected case-insensitive name match")
		}
		if !matchesFilter("pk_point", kLookup.String(), "LOOKUP") {
			t.Fatal("expected kind substring match")
		}
		if matchesFilter("pk_point", kLookup.String(), "fts") {
			t.Fatal("did not expect fts filter to match pk_point")
		}
	})

	for _, suiteName := range []string{"native", "anchor"} {
		t.Run(suiteName, func(t *testing.T) {
			outPath := filepath.Join(tmp, suiteName+".json")
			cpuPath := filepath.Join(tmp, suiteName+".cpu.prof")
			memBasePath := filepath.Join(tmp, suiteName+".base.prof")
			memPath := filepath.Join(tmp, suiteName+".mem.prof")

			cfg := suiteConfig{
				engines:     []string{"ghala"},
				n:           100,
				iters:       1,
				warmup:      0,
				concurrency: 1,
				durability:  "process-crash",
				sqliteSync:  "NORMAL",
				filter:      "pk_point",
				out:         outPath,
				cpuprofile:  cpuPath,
				membase:     memBasePath,
				memprofile:  memPath,
			}
			if err := runSuite(ctx, suiteName, cfg); err != nil {
				t.Fatalf("runSuite(%s): %v", suiteName, err)
			}

			rep, err := loadReport(outPath)
			if err != nil {
				t.Fatalf("loadReport: %v", err)
			}
			if len(rep.Cases) != 1 || !strings.Contains(rep.Cases[0].Name, "pk_point") {
				t.Fatalf("expected 1 filtered pk_point case, got %+v", rep.Cases)
			}

			// Verify -compare against the just-written report works cleanly.
			cfg.compare = outPath
			cfg.out = "-"
			cfg.cpuprofile = ""
			cfg.membase = ""
			cfg.memprofile = ""
			if err := runSuite(ctx, suiteName, cfg); err != nil {
				t.Fatalf("runSuite(%s) compare: %v", suiteName, err)
			}

			for _, p := range []string{cpuPath, memBasePath, memPath} {
				fi, statErr := os.Stat(p)
				var size int64
				if fi != nil {
					size = fi.Size()
				}
				if statErr != nil || size == 0 {
					t.Fatalf("expected non-empty profile %s, statErr=%v size=%d", p, statErr, size)
				}
			}

			cfg.filter = "nonexistent_case_xyz"
			if err := runSuite(ctx, suiteName, cfg); err == nil {
				t.Fatalf("expected error for unmatched filter in %s", suiteName)
			}
		})
	}
}
