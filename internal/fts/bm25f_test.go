package fts_test

import (
	"errors"
	"math"
	"math/rand/v2"
	"testing"

	"ghala.dev/internal/fts"
)

func TestBM25FIDFAndScoring(t *testing.T) {
	// Positive BM25+ IDF even when df == N in small corpora.
	for _, tc := range []struct {
		n, df uint64
	}{
		{1, 1},
		{2, 2},
		{10, 8},
		{100, 5},
	} {
		idf := fts.IDF(tc.n, tc.df)
		if idf <= 0 || math.IsNaN(idf) || math.IsInf(idf, 0) {
			t.Errorf("IDF(%d, %d) = %v, want finite > 0", tc.n, tc.df, idf)
		}
	}
	if fts.IDF(0, 1) != 0 || fts.IDF(10, 0) != 0 {
		t.Errorf("expected 0 IDF for N=0 or df=0")
	}

	fields := []fts.FieldStats{
		{AvgFieldLen: 5.0, DocCount: 100},
		{AvgFieldLen: 50.0, DocCount: 100},
	}
	scorer, err := fts.NewBM25FScorer(fields, fts.BM25FConfig{})
	if err != nil {
		t.Fatalf("NewBM25FScorer: %v", err)
	}

	// Zero tf -> zero score.
	if s := scorer.ScoreTerm(10, []uint32{0, 0}, []uint32{5, 50}, nil); s != 0 {
		t.Errorf("zero tf score = %v, want 0", s)
	}

	// Higher TF and higher field weight must increase score.
	sLow := scorer.ScoreTerm(10, []uint32{1, 0}, []uint32{5, 50}, nil)
	sHighTF := scorer.ScoreTerm(10, []uint32{3, 0}, []uint32{5, 50}, nil)
	if !(sLow > 0 && sHighTF > sLow) {
		t.Errorf("expected monotonic TF score: sLow=%v sHighTF=%v", sLow, sHighTF)
	}

	sTitleBoost := scorer.ScoreTerm(10, []uint32{1, 0}, []uint32{5, 50}, []float64{3.0, 1.0})
	if !(sTitleBoost > sLow) {
		t.Errorf("expected weight boost to increase score: boost=%v base=%v", sTitleBoost, sLow)
	}

	// Shorter document field scores higher than longer document field for equal TF.
	sShort := scorer.ScoreTerm(10, []uint32{1, 0}, []uint32{2, 50}, nil)
	sLong := scorer.ScoreTerm(10, []uint32{1, 0}, []uint32{20, 50}, nil)
	if !(sShort > sLong) {
		t.Errorf("expected shorter field to score higher: short=%v long=%v", sShort, sLong)
	}

	// Config validation errors.
	if _, err := fts.NewBM25FScorer(nil, fts.BM25FConfig{}); !errors.Is(err, fts.ErrInvalidWeights) {
		t.Errorf("empty fields err = %v", err)
	}
	if _, err := fts.NewBM25FScorer(fields, fts.BM25FConfig{K1: -1}); !errors.Is(err, fts.ErrInvalidWeights) {
		t.Errorf("negative K1 err = %v", err)
	}
	if _, err := fts.NewBM25FScorer(
		fields,
		fts.BM25FConfig{B: []float64{1.5, 0.5}},
	); !errors.Is(
		err,
		fts.ErrInvalidWeights,
	) {
		t.Errorf("out-of-range B err = %v", err)
	}
	if _, err := fts.NewBM25FScorer(
		fields,
		fts.BM25FConfig{B: []float64{0.5}},
	); !errors.Is(
		err,
		fts.ErrInvalidWeights,
	) {
		t.Errorf("mismatched B len err = %v", err)
	}
	if _, err := fts.NewBM25FScorer(
		fields,
		fts.BM25FConfig{Weights: []float64{1}},
	); !errors.Is(
		err,
		fts.ErrInvalidWeights,
	) {
		t.Errorf("mismatched Weights len err = %v", err)
	}
	if _, err := fts.NewBM25FScorer(
		[]fts.FieldStats{{AvgFieldLen: -1, DocCount: 1}},
		fts.BM25FConfig{},
	); !errors.Is(
		err,
		fts.ErrInvalidWeights,
	) {
		t.Errorf("negative AvgFieldLen err = %v", err)
	}
	if err := fts.ValidateWeights([]float64{-1, 1}, 2); !errors.Is(err, fts.ErrInvalidWeights) {
		t.Errorf("negative weight err = %v", err)
	}
	if err := fts.ValidateWeights([]float64{1, 2}, 0); !errors.Is(err, fts.ErrInvalidWeights) {
		t.Errorf("zero fieldCount err = %v", err)
	}
	if err := fts.ValidateWeights([]float64{1, 2}, 2); err != nil {
		t.Errorf("valid weights err = %v", err)
	}

	// Explicit config weights, NormTF edge cases, and Inf NormTF ceiling.
	customScorer, err := fts.NewBM25FScorer(fields, fts.BM25FConfig{
		K1:      1.5,
		B:       []float64{0.5, 0.8},
		Weights: []float64{2.0, 0.5},
	})
	if err != nil {
		t.Fatalf("custom NewBM25FScorer: %v", err)
	}
	if customScorer.NormTF(-1, 1, 1) != 0 || customScorer.NormTF(0, 0, 5) != 0 {
		t.Errorf("expected 0 NormTF on invalid/zero tf")
	}
	if customScorer.BlockMaxScoreFromNormTF(10, []float64{math.Inf(1), 0}, nil) <= 0 {
		t.Errorf("expected positive ceiling for +Inf maxNormTF")
	}
	if fts.IDF(5, 10) <= 0 {
		t.Errorf("expected clamped df > N IDF > 0")
	}
}

func TestBlockMaxUpperBoundNeverPrunes(t *testing.T) {
	rng := rand.New(rand.NewPCG(42, 99))

	for trial := range 250 {
		numFields := 1 + rng.IntN(4)
		docCount := uint64(1 + rng.IntN(500))
		df := uint64(1 + rng.IntN(int(docCount)))

		fields := make([]fts.FieldStats, numFields)
		bVals := make([]float64, numFields)
		weights := make([]float64, numFields)
		for f := range numFields {
			avg := float64(rng.IntN(100)) // includes 0 edge case occasionally
			if rng.IntN(10) > 0 && avg == 0 {
				avg = 1 + rng.Float64()*80
			}
			fields[f] = fts.FieldStats{AvgFieldLen: avg, DocCount: docCount}
			bVals[f] = rng.Float64()
			if trial == 0 && f == 0 {
				bVals[f] = 1.0 // explicitly test b=1.0 edge case
			}
			weights[f] = rng.Float64() * 5.0
		}

		k1 := 0.5 + rng.Float64()*2.0
		scorer, err := fts.NewBM25FScorer(fields, fts.BM25FConfig{K1: k1, B: bVals})
		if err != nil {
			t.Fatalf("trial %d NewBM25FScorer: %v", trial, err)
		}

		blockSize := 4 + rng.IntN(20)
		docTFs := make([][]uint32, blockSize)
		docLens := make([][]uint32, blockSize)
		bounds := make([]fts.FieldBlockBound, numFields)
		maxNormTF := make([]float64, numFields)

		for d := range blockSize {
			docTFs[d] = make([]uint32, numFields)
			docLens[d] = make([]uint32, numFields)
			for f := range numFields {
				tf := uint32(rng.IntN(12))
				var fl uint32
				if tf > 0 {
					fl = tf + uint32(rng.IntN(40))
				} else {
					fl = uint32(rng.IntN(40))
				}
				docTFs[d][f] = tf
				docLens[d][f] = fl
				if tf > 0 {
					if tf > bounds[f].MaxTF {
						bounds[f].MaxTF = tf
					}
					if bounds[f].MinFieldLen == 0 || fl < bounds[f].MinFieldLen {
						bounds[f].MinFieldLen = fl
					}
					ntf := scorer.NormTF(f, tf, fl)
					if ntf > maxNormTF[f] {
						maxNormTF[f] = ntf
					}
				}
			}
		}

		ubFromBounds := scorer.BlockMaxScore(df, bounds, weights)
		ubFromNormTF := scorer.BlockMaxScoreFromNormTF(df, maxNormTF, weights)

		for d := range blockSize {
			score := scorer.ScoreTerm(df, docTFs[d], docLens[d], weights)
			if score > ubFromBounds {
				t.Fatalf("trial %d doc %d: score %v > BlockMaxScore %v", trial, d, score, ubFromBounds)
			}
			if score > ubFromNormTF {
				t.Fatalf("trial %d doc %d: score %v > BlockMaxScoreFromNormTF %v", trial, d, score, ubFromNormTF)
			}
		}
	}

	// Explicit test for b=1.0 with MinFieldLen=0 (untracked min len) ceiling.
	sc, err := fts.NewBM25FScorer([]fts.FieldStats{{AvgFieldLen: 10, DocCount: 10}}, fts.BM25FConfig{
		K1: 1.2,
		B:  []float64{1.0},
	})
	if err != nil {
		t.Fatalf("NewBM25FScorer: %v", err)
	}
	ub := sc.BlockMaxScore(2, []fts.FieldBlockBound{{MaxTF: 5, MinFieldLen: 0}}, nil)
	score := sc.ScoreTerm(2, []uint32{5}, []uint32{1}, nil)
	if score > ub || math.IsNaN(ub) || math.IsInf(ub, 0) {
		t.Fatalf("b=1.0 MinFieldLen=0 edge: score=%v ub=%v", score, ub)
	}

	// Huge finite weights (1e308) and tfNorm >= 1e20 must not produce NaN or exceed BlockMaxScore by 1 ULP.
	sc2, err := fts.NewBM25FScorer([]fts.FieldStats{
		{AvgFieldLen: 10, DocCount: 10},
		{AvgFieldLen: 10, DocCount: 10},
	}, fts.BM25FConfig{
		K1: 1.2,
		B:  []float64{1.0, 0.75},
	})
	if err != nil {
		t.Fatalf("NewBM25FScorer sc2: %v", err)
	}
	hugeW := []float64{1e308, 1e308}
	hugeScore := sc2.ScoreTerm(2, []uint32{2, 2}, []uint32{1, 1}, hugeW)
	if math.IsNaN(hugeScore) || math.IsInf(hugeScore, 0) || hugeScore <= 0 {
		t.Fatalf("huge weights ScoreTerm = %v, want finite > 0", hugeScore)
	}
	hugeUB := sc2.BlockMaxScore(2, []fts.FieldBlockBound{
		{MaxTF: 2, MinFieldLen: 0},
		{MaxTF: 2, MinFieldLen: 1},
	}, hugeW)
	if math.IsNaN(hugeUB) || math.IsInf(hugeUB, 0) || hugeScore > hugeUB {
		t.Fatalf("huge weights BlockMaxScore violation: score=%v ub=%v", hugeScore, hugeUB)
	}
	infNormUB := sc2.BlockMaxScoreFromNormTF(2, []float64{math.Inf(1), 1}, hugeW)
	if math.IsNaN(infNormUB) || math.IsInf(infNormUB, 0) || hugeScore > infNormUB {
		t.Fatalf("Inf normTF BlockMaxScoreFromNormTF violation: score=%v ub=%v", hugeScore, infNormUB)
	}

	// Large tfNorm >= 1e20 saturating to idf*(k1+1) with b=1.0, MinFieldLen=0 must still satisfy score <= ub.
	largeW := []float64{1e25, 0}
	satScore := sc.ScoreTerm(2, []uint32{10}, []uint32{1}, largeW)
	satUB := sc.BlockMaxScore(2, []fts.FieldBlockBound{{MaxTF: 10, MinFieldLen: 0}}, largeW)
	if satScore > satUB {
		t.Fatalf("saturated b=1.0 MinFieldLen=0: score=%v > ub=%v", satScore, satUB)
	}

	// Finite tfNorm=1e308 must not overflow tfNorm*(k1+1) to +Inf.
	scSingle, err := fts.NewBM25FScorer([]fts.FieldStats{{AvgFieldLen: 10, DocCount: 10}}, fts.BM25FConfig{
		K1: 1.2,
		B:  []float64{0.75},
	})
	if err != nil {
		t.Fatalf("NewBM25FScorer scSingle: %v", err)
	}
	w1e308 := []float64{1e308}
	s308 := scSingle.ScoreTerm(2, []uint32{1}, []uint32{10}, w1e308)
	ub308 := scSingle.BlockMaxScore(2, []fts.FieldBlockBound{{MaxTF: 1, MinFieldLen: 10}}, w1e308)
	if math.IsNaN(s308) || math.IsInf(s308, 0) || math.IsNaN(ub308) || math.IsInf(ub308, 0) || s308 > ub308 {
		t.Fatalf("w=1e308 finite tfNorm overflow: score=%v ub=%v", s308, ub308)
	}

	// Both w*tf and nf overflowing to +Inf must not produce +Inf/+Inf = NaN.
	scTinyAvg, err := fts.NewBM25FScorer([]fts.FieldStats{{AvgFieldLen: 1e-305, DocCount: 10}}, fts.BM25FConfig{
		K1: 1.2,
		B:  []float64{1.0},
	})
	if err != nil {
		t.Fatalf("NewBM25FScorer scTinyAvg: %v", err)
	}
	sBothInf := scTinyAvg.ScoreTerm(2, []uint32{2}, []uint32{1_000_000}, w1e308)
	ubBothInf := scTinyAvg.BlockMaxScore(2, []fts.FieldBlockBound{{MaxTF: 2, MinFieldLen: 1_000_000}}, w1e308)
	if math.IsNaN(sBothInf) || math.IsInf(sBothInf, 0) || math.IsNaN(ubBothInf) || math.IsInf(ubBothInf, 0) ||
		sBothInf > ubBothInf {
		t.Fatalf("both overflow NaN check: score=%v ub=%v", sBothInf, ubBothInf)
	}
}
