package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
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

			// Verify -compare against the just-written report works.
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

func TestNativeSuite_MVCCWriterIsolatedFromOtherCases(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()

	runNative := func(name, filter string) map[string]caseResult {
		t.Helper()
		outPath := filepath.Join(tmp, name+".json")
		cfg := suiteConfig{
			engines:     []string{"ghala"},
			n:           100,
			iters:       10,
			warmup:      2,
			concurrency: 1,
			durability:  "process-crash",
			sqliteSync:  "NORMAL",
			filter:      filter,
			out:         outPath,
		}
		if err := runSuite(ctx, "native", cfg); err != nil {
			t.Fatalf("runSuite(native, %q): %v", filter, err)
		}
		rep, err := loadReport(outPath)
		if err != nil {
			t.Fatalf("loadReport(%s): %v", outPath, err)
		}
		byName := make(map[string]caseResult, len(rep.Cases))
		for _, c := range rep.Cases {
			byName[c.Name] = c
		}
		return byName
	}

	full := runNative("full", "")
	isoDriver := runNative("iso_driver", "native_driver_overhead")
	isoFTS := runNative("iso_fts", "native_fts_search_and_trigram")

	mvccRes, ok := full["native_mvcc_reader_under_writer"]
	if !ok || mvccRes.Error != "" {
		t.Fatalf("unexpected native_mvcc_reader_under_writer result: %+v", mvccRes)
	}

	fullDriver := full["native_driver_overhead"].AllocsPerOp
	wantDriver := isoDriver["native_driver_overhead"].AllocsPerOp
	diff := int64(fullDriver) - int64(wantDriver)
	if diff < -5 || diff > 5 {
		t.Fatalf("native_driver_overhead allocs polluted: full=%d isolated=%d", fullDriver, wantDriver)
	}

	fullFTS := full["native_fts_search_and_trigram"].AllocsPerOp
	wantFTS := isoFTS["native_fts_search_and_trigram"].AllocsPerOp
	ftsDiff := int64(fullFTS) - int64(wantFTS)
	limit := max(int64(wantFTS)*15/100, 50)
	if ftsDiff < -limit || ftsDiff > limit {
		t.Fatalf("native_fts_search_and_trigram allocs polluted: full=%d isolated=%d", fullFTS, wantFTS)
	}
}

func TestRunNativeCaseLifecycle(t *testing.T) {
	var order []string
	st := runNativeCase(nativeCase{
		name:   "ok_case",
		kind:   kFeature,
		before: func() error { order = append(order, "before"); return nil },
		fn:     func(i int) error { order = append(order, "fn"); return nil },
		after:  func() error { order = append(order, "after"); return nil },
	}, 0, 2)
	if st.err != nil {
		t.Fatalf("ok_case unexpected error: %v", st.err)
	}
	wantOrder := []string{"before", "fn", "fn", "after"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("lifecycle order = %v, want %v", order, wantOrder)
	}

	errFn := errors.New("fn failed")
	errAfter := errors.New("after failed")
	afterRan := false
	stFnErr := runNativeCase(nativeCase{
		name:   "fn_err",
		kind:   kLookup,
		before: func() error { return nil },
		fn:     func(i int) error { return errFn },
		after:  func() error { afterRan = true; return errAfter },
	}, 0, 1)
	if !afterRan || !errors.Is(stFnErr.err, errFn) {
		t.Fatalf("fn_err got afterRan=%v err=%v, want true/%v", afterRan, stFnErr.err, errFn)
	}

	stAfterErr := runNativeCase(nativeCase{
		name:   "after_err",
		kind:   kLookup,
		before: func() error { return nil },
		fn:     func(i int) error { return nil },
		after:  func() error { return errAfter },
	}, 0, 1)
	if !errors.Is(stAfterErr.err, errAfter) {
		t.Fatalf("after_err got err=%v, want %v", stAfterErr.err, errAfter)
	}

	errBefore := errors.New("before failed")
	fnOrAfterRan := false
	stBeforeErr := runNativeCase(nativeCase{
		name:   "before_err",
		kind:   kLookup,
		before: func() error { return errBefore },
		fn:     func(i int) error { fnOrAfterRan = true; return nil },
		after:  func() error { fnOrAfterRan = true; return nil },
	}, 0, 1)
	if fnOrAfterRan || !errors.Is(stBeforeErr.err, errBefore) {
		t.Fatalf("before_err got fnOrAfterRan=%v err=%v, want false/%v", fnOrAfterRan, stBeforeErr.err, errBefore)
	}

	panicAfterRan := false
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic from fn to propagate")
			}
		}()
		runNativeCase(nativeCase{
			name:  "fn_panic",
			kind:  kLookup,
			fn:    func(i int) error { panic("boom") },
			after: func() error { panicAfterRan = true; return nil },
		}, 0, 1)
	}()
	if !panicAfterRan {
		t.Fatal("expected after hook to run when fn panics")
	}
}
