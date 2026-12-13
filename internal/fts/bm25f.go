package fts

import (
	"fmt"
	"math"
)

const (
	// DefaultK1 is the standard BM25F term-frequency saturation parameter.
	DefaultK1 = 1.2
	// DefaultB is the standard BM25F field-length normalization parameter.
	DefaultB = 0.75
	// wandBoundMarginULPs guards against multi-field float64 summation rounding.
	wandBoundMarginULPs = 4
)

// FieldStats describes corpus-wide statistics for one indexed text column.
type FieldStats struct {
	AvgFieldLen float64
	DocCount    uint64
}

// FieldBlockBound records the per-field maxima/minima needed for Block-Max WAND upper bounds.
type FieldBlockBound struct {
	MaxTF       uint32
	MinFieldLen uint32
}

// BM25FConfig configures BM25F scoring parameters and default per-field weights.
type BM25FConfig struct {
	K1      float64
	B       []float64
	Weights []float64
}

// BM25FScorer computes multi-field BM25F term scores and Block-Max WAND upper bounds.
type BM25FScorer struct {
	fields   []FieldStats
	docCount uint64
	k1       float64
	b        []float64
	weights  []float64
}

// NewBM25FScorer constructs and validates a BM25FScorer for the given field statistics.
func NewBM25FScorer(fields []FieldStats, cfg BM25FConfig) (*BM25FScorer, error) {
	if len(fields) == 0 {
		return nil, fmt.Errorf("%w: at least one field required", ErrInvalidWeights)
	}

	k1 := cfg.K1
	if k1 == 0 {
		k1 = DefaultK1
	}
	if k1 < 0 || math.IsNaN(k1) || math.IsInf(k1, 0) {
		return nil, fmt.Errorf("%w: invalid k1=%v", ErrInvalidWeights, cfg.K1)
	}

	copiedFields := make([]FieldStats, len(fields))
	var docCount uint64
	for i, fs := range fields {
		if fs.AvgFieldLen < 0 || math.IsNaN(fs.AvgFieldLen) || math.IsInf(fs.AvgFieldLen, 0) {
			return nil, fmt.Errorf("%w: invalid AvgFieldLen=%v at field %d", ErrInvalidWeights, fs.AvgFieldLen, i)
		}
		copiedFields[i] = fs
		if fs.DocCount > docCount {
			docCount = fs.DocCount
		}
	}

	bVals := make([]float64, len(fields))
	if len(cfg.B) == 0 {
		for i := range bVals {
			bVals[i] = DefaultB
		}
	} else {
		if len(cfg.B) != len(fields) {
			return nil, fmt.Errorf("%w: b count %d != field count %d", ErrInvalidWeights, len(cfg.B), len(fields))
		}
		for i, b := range cfg.B {
			if b < 0 || b > 1 || math.IsNaN(b) {
				return nil, fmt.Errorf("%w: b[%d]=%v must be in [0, 1]", ErrInvalidWeights, i, b)
			}
			bVals[i] = b
		}
	}

	weights := make([]float64, len(fields))
	if len(cfg.Weights) == 0 {
		for i := range weights {
			weights[i] = 1.0
		}
	} else {
		if err := ValidateWeights(cfg.Weights, len(fields)); err != nil {
			return nil, err
		}
		copy(weights, cfg.Weights)
	}

	return &BM25FScorer{
		fields:   copiedFields,
		docCount: docCount,
		k1:       k1,
		b:        bVals,
		weights:  weights,
	}, nil
}

// ValidateWeights checks that query-time field weights are non-negative finite numbers matching fieldCount.
func ValidateWeights(weights []float64, fieldCount int) error {
	if fieldCount <= 0 {
		return fmt.Errorf("%w: invalid field count %d", ErrInvalidWeights, fieldCount)
	}
	if len(weights) != fieldCount {
		return fmt.Errorf("%w: weight count %d != field count %d", ErrInvalidWeights, len(weights), fieldCount)
	}
	for i, w := range weights {
		if w < 0 || math.IsNaN(w) || math.IsInf(w, 0) {
			return fmt.Errorf("%w: weight[%d]=%v must be finite >= 0", ErrInvalidWeights, i, w)
		}
	}
	return nil
}

// IDF computes the strictly positive BM25+ inverse document frequency for docCount and df.
func IDF(docCount, df uint64) float64 {
	if docCount == 0 || df == 0 {
		return 0
	}
	if df > docCount {
		df = docCount
	}
	return math.Log(1.0 + (float64(docCount-df)+0.5)/(float64(df)+0.5))
}

// IDF returns the corpus IDF for a term with document frequency df.
func (s *BM25FScorer) IDF(df uint64) float64 {
	return IDF(s.docCount, df)
}

func (s *BM25FScorer) normFactor(field int, fieldLen uint32) float64 {
	avg := s.fields[field].AvgFieldLen
	if avg <= 0 {
		return 1.0
	}
	b := s.b[field]
	return (1.0 - b) + b*(float64(fieldLen)/avg)
}

func (s *BM25FScorer) effectiveWeight(field int, weightsOverride []float64) float64 {
	if len(weightsOverride) == 0 || field >= len(weightsOverride) {
		return s.weights[field]
	}
	w := weightsOverride[field]
	if w < 0 || math.IsNaN(w) || math.IsInf(w, 0) {
		return 0
	}
	return w
}

// NormTF computes the length-normalized term frequency contribution for a single field.
func (s *BM25FScorer) NormTF(field int, tf, fieldLen uint32) float64 {
	if field < 0 || field >= len(s.fields) || tf == 0 {
		return 0
	}
	nf := s.normFactor(field, fieldLen)
	if nf <= 0 {
		nf = 1.0
	}
	return float64(tf) / nf
}

// ScoreTerm computes the BM25F score contribution of one term in one document.
func (s *BM25FScorer) ScoreTerm(df uint64, tfs, fieldLens []uint32, weightsOverride []float64) float64 {
	idf := s.IDF(df)
	if idf <= 0 {
		return 0
	}
	n := min(len(s.fields), len(tfs))
	var tfNorm float64
	for f := range n {
		if tfs[f] == 0 {
			continue
		}
		w := s.effectiveWeight(f, weightsOverride)
		if w <= 0 {
			continue
		}
		var fl uint32
		if f < len(fieldLens) {
			fl = fieldLens[f]
		}
		nf := s.normFactor(f, fl)
		if nf <= 0 {
			nf = 1.0
		}
		tfNorm += w * (float64(tfs[f]) / nf)
	}
	if tfNorm <= 0 {
		return 0
	}
	if math.IsInf(tfNorm, 1) {
		return idf * (s.k1 + 1.0)
	}
	return idf * ((s.k1 + 1.0) / (1.0 + s.k1/tfNorm))
}

// BlockMaxScore computes an upper bound >= max_{d in block} ScoreTerm(d) for Block-Max WAND.
func (s *BM25FScorer) BlockMaxScore(df uint64, bounds []FieldBlockBound, weightsOverride []float64) float64 {
	idf := s.IDF(df)
	if idf <= 0 {
		return 0
	}
	n := min(len(s.fields), len(bounds))
	var tfNormUB float64
	for f := range n {
		if bounds[f].MaxTF == 0 {
			continue
		}
		w := s.effectiveWeight(f, weightsOverride)
		if w <= 0 {
			continue
		}
		nf := s.normFactor(f, bounds[f].MinFieldLen)
		if nf <= 0 {
			// b == 1.0 with unknown/zero MinFieldLen: asymptotic BM25F ceiling is idf*(k1+1).
			return s.upperBoundCeiling(idf)
		}
		tfNormUB += w * (float64(bounds[f].MaxTF) / nf)
	}
	return s.saturateUpperBound(idf, tfNormUB)
}

// BlockMaxScoreFromNormTF computes a Block-Max WAND upper bound from per-field max normalized TFs.
func (s *BM25FScorer) BlockMaxScoreFromNormTF(df uint64, maxNormTF, weightsOverride []float64) float64 {
	idf := s.IDF(df)
	if idf <= 0 {
		return 0
	}
	n := min(len(s.fields), len(maxNormTF))
	var tfNormUB float64
	for f := range n {
		ntf := maxNormTF[f]
		if ntf <= 0 || math.IsNaN(ntf) {
			continue
		}
		if math.IsInf(ntf, 1) {
			return s.upperBoundCeiling(idf)
		}
		w := s.effectiveWeight(f, weightsOverride)
		if w <= 0 {
			continue
		}
		tfNormUB += w * ntf
	}
	return s.saturateUpperBound(idf, tfNormUB)
}

func (s *BM25FScorer) upperBoundCeiling(idf float64) float64 {
	if idf <= 0 {
		return 0
	}
	ub := idf * (s.k1 + 1.0)
	for range wandBoundMarginULPs + len(s.fields) {
		ub = math.Nextafter(ub, math.Inf(1))
	}
	return ub
}

func (s *BM25FScorer) saturateUpperBound(idf, tfNormUB float64) float64 {
	if idf <= 0 || tfNormUB <= 0 {
		return 0
	}
	if math.IsInf(tfNormUB, 1) {
		return s.upperBoundCeiling(idf)
	}
	ub := idf * ((s.k1 + 1.0) / (1.0 + s.k1/tfNormUB))
	for range wandBoundMarginULPs + len(s.fields) {
		ub = math.Nextafter(ub, math.Inf(1))
	}
	return ub
}
