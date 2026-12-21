package fts

import (
	"regexp/syntax"
	"testing"
)

func TestAnalyzeRepeatTruncatedExactCleared(t *testing.T) {
	re, err := syntax.Parse(`a{10}`, syntax.Perl)
	if err != nil {
		t.Fatalf("syntax.Parse: %v", err)
	}
	var ex trigramExtractor
	info := ex.analyzeRegex(re)
	if info.exact != nil {
		t.Fatalf("analyzeRegex(a{10}).exact = %v, want nil", info.exact)
	}
	if _, ok := info.must["aaa"]; !ok {
		t.Fatalf("analyzeRegex(a{10}).must = %v, want 'aaa'", info.must)
	}
}
