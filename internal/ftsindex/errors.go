// Package ftsindex implements paged Format v1 full-text and trigram inverted
// indexes over Pager using KindFTSManifest and KindFTSSegment page chains.
package ftsindex

import (
	"errors"
	"fmt"

	"ghala.dev/internal/fts"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
)

// Format v1 FTS index structural limits and compaction defaults.
const (
	MaxFields                  = 2048
	BlockSize                  = 128
	CompactionTierThreshold    = 4
	CompactionDeadRatioPercent = 30
	MaxPrefixExpansions        = 1024
)

// Sentinel errors returned by internal/ftsindex.
var (
	ErrInvalidArgument = errors.New("ftsindex: invalid argument")
	ErrCorruptIndex    = errors.New("ftsindex: corrupt FTS index")
	ErrInvalidUTF8     = fts.ErrInvalidUTF8
)

func wrapPageErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, page.ErrCorruptPage) ||
		errors.Is(err, page.ErrInvalidPageKind) ||
		errors.Is(err, page.ErrInvalidPageID) ||
		errors.Is(err, pager.ErrInvalidPageID) {
		return fmt.Errorf("%w: %w", ErrCorruptIndex, err)
	}
	return err
}
