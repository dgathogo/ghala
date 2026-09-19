package page

import "testing"

func BenchmarkPageDirectory_LockFreeRead(b *testing.B) {
	reclaimer := NewEpochReclaimer(16)
	defer reclaimer.Close()

	pd := NewPageDirectory(100, reclaimer)
	buf := reclaimer.Allocate()
	pd.Store(1, buf)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		p := pd.Load(1)
		if p == nil {
			b.Fatal("load failed")
		}
	}
}

func BenchmarkCoW_UpdateAndSwap(b *testing.B) {
	reclaimer := NewEpochReclaimer(16)
	defer reclaimer.Close()

	pd := NewPageDirectory(100, reclaimer)
	cow := NewCoWManager(pd, reclaimer)

	initBuf := reclaimer.Allocate()
	pd.Store(1, initBuf)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		oldBuf, newBuf, err := cow.BeginCoW(1)
		if err != nil {
			b.Fatal(err)
		}
		newBuf.Data[0] = 0x42
		if !cow.CommitCoW(1, oldBuf, newBuf) {
			b.Fatal("commit failed")
		}
		reclaimer.Reclaim()
	}
}
