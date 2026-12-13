// Package fts provides pure-stdlib full-text and trigram tokenizers,
// forgiving/strict query parsing, BM25F scoring & upper bounds, and
// mandatory trigram extraction for substring and regex acceleration.
package fts

import "errors"

// Sentinel errors returned by package fts.
var (
	ErrInvalidUTF8      = errors.New("fts: invalid UTF-8")
	ErrInvalidTokenizer = errors.New("fts: invalid tokenizer")
	ErrInvalidQuery     = errors.New("fts: invalid FTS query")
	ErrInvalidMode      = errors.New("fts: invalid query mode")
	ErrInvalidRegex     = errors.New("fts: invalid regex")
	ErrInvalidWeights   = errors.New("fts: invalid BM25F weights")
)
