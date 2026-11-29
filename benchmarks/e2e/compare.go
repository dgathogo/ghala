package main

import (
	"encoding/json/v2"
	"fmt"
	"os"
)

func loadReport(path string) (report, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return report{}, err
	}
	var rep report
	if err := json.Unmarshal(data, &rep); err != nil {
		return report{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return rep, nil
}

func compareFiles(oldPath, newPath string) error {
	oldRep, err := loadReport(oldPath)
	if err != nil {
		return err
	}
	newRep, err := loadReport(newPath)
	if err != nil {
		return err
	}
	printComparison(oldRep, newRep)
	return nil
}

func compareWithFile(oldPath string, newRep report) error {
	oldRep, err := loadReport(oldPath)
	if err != nil {
		return err
	}
	printComparison(oldRep, newRep)
	return nil
}

func printComparison(oldRep, newRep report) {
	type key struct {
		name   string
		engine string
	}
	oldMap := make(map[key]caseResult, len(oldRep.Cases))
	for _, c := range oldRep.Cases {
		oldMap[key{c.Name, c.Engine}] = c
	}

	fmt.Printf("\n=== E2E Comparison (old: %s/%d stations -> new: %s/%d stations) ===\n",
		oldRep.Meta.Machine, oldRep.Meta.Stations, newRep.Meta.Machine, newRep.Meta.Stations)
	fmt.Printf(
		"%-26s %-7s %11s %11s %9s %11s %11s %9s\n",
		"case", "engine", "old p50", "new p50", "p50 Δ", "old allocs", "new allocs", "alloc Δ",
	)
	for _, nc := range newRep.Cases {
		oc, ok := oldMap[key{nc.Name, nc.Engine}]
		if !ok {
			fmt.Printf(
				"%-26s %-7s %11s %11s %9s %11s %11d %9s\n",
				nc.Name, nc.Engine, "-", fmtMs(nc.P50Ms), "new", "-", nc.AllocsPerOp, "new",
			)
			continue
		}
		if nc.Error != "" || oc.Error != "" {
			fmt.Printf("%-26s %-7s ERROR (old=%q new=%q)\n", nc.Name, nc.Engine, oc.Error, nc.Error)
			continue
		}
		fmt.Printf(
			"%-26s %-7s %11s %11s %9s %11d %11d %9s\n",
			nc.Name, nc.Engine,
			fmtMs(oc.P50Ms), fmtMs(nc.P50Ms), pctDeltaFloat(oc.P50Ms, nc.P50Ms),
			oc.AllocsPerOp, nc.AllocsPerOp, pctDeltaUint(oc.AllocsPerOp, nc.AllocsPerOp),
		)
	}
}

func fmtMs(v float64) string {
	switch {
	case v == 0:
		return "0"
	case v < 0.001:
		return fmt.Sprintf("%.0fns", v*1e6)
	case v < 1:
		return fmt.Sprintf("%.1fµs", v*1e3)
	case v < 1000:
		return fmt.Sprintf("%.2fms", v)
	default:
		return fmt.Sprintf("%.2fs", v/1e3)
	}
}

func pctDeltaFloat(oldVal, newVal float64) string {
	if oldVal == 0 {
		if newVal == 0 {
			return "0.0%"
		}
		return "n/a"
	}
	return fmt.Sprintf("%+.1f%%", ((newVal-oldVal)/oldVal)*100)
}

func pctDeltaUint(oldVal, newVal uint64) string {
	if oldVal == 0 {
		if newVal == 0 {
			return "0.0%"
		}
		return "n/a"
	}
	return fmt.Sprintf("%+.1f%%", ((float64(newVal)-float64(oldVal))/float64(oldVal))*100)
}
