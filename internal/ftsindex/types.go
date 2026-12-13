package ftsindex

import "ghala.dev/internal/fts"

// Config configures a newly created FTS index.
type Config struct {
	Tokenizer  fts.TokenizerKind
	FieldCount int
}

// Document represents a multi-field document keyed by its clustered RowKey.
type Document struct {
	RowKey int64
	Fields []string
}

// VerifyStats summarizes the structure and counts of a verified FTS index.
type VerifyStats struct {
	Tokenizer       fts.TokenizerKind
	FieldCount      int
	LiveDocCount    uint64
	SegmentCount    int
	ManifestPages   int
	SegmentPages    int
	TotalDocEntries int64
	TotalTombstones int64
	TotalTerms      int64
	TotalBlocks     int64
}
