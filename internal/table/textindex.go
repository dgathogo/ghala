package table

import (
	"strings"
	"unicode/utf8"

	"github.com/dgathogo/zenithdb/internal/page"
)

const textIndexKeySize = 1 + 3 + page.RowIDSize

func textIndexKey(colOrdinal int, t [3]byte, rowID page.RowID) []byte {
	key := make([]byte, textIndexKeySize)
	key[0] = byte(colOrdinal)
	copy(key[1:], t[:])
	_ = rowID.Encode(key[4:])
	return key
}

// TextTrigrams returns the distinct 3-byte trigrams of s, lowercased. A string
// shorter than 3 bytes yields none. The trigrams are the keys of a full-text
// index: a substring query of at least 3 bytes is answered by intersecting the
// row sets of its trigrams, then re-verified with a substring test.
func TextTrigrams(s string) [][3]byte {
	if len(s) < 3 {
		return nil
	}
	out := make([][3]byte, 0, min(len(s)-2, 64))
	_ = visitTrigrams(s, func(t [3]byte) error {
		out = append(out, t)
		return nil
	})
	if len(out) == 0 {
		return nil
	}
	return out
}

func visitTrigrams(s string, visit func(t [3]byte) error) error {
	if len(s) < 3 {
		return nil
	}
	if isASCIIString(s) {
		var lowerArr [256]byte
		var lower []byte
		if len(s) <= len(lowerArr) {
			lower = lowerArr[:len(s)]
		} else {
			lower = make([]byte, len(s))
		}
		for i := range len(s) {
			b := s[i]
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			lower[i] = b
		}
		return visitUniqueTrigrams(lower, visit)
	}
	lower := strings.ToLower(s)
	if len(lower) < 3 {
		return nil
	}
	return visitUniqueTrigrams(lower, visit)
}

func isASCIIString(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func visitUniqueTrigrams[S ~string | ~[]byte](lower S, visit func(t [3]byte) error) error {
	nTrigrams := len(lower) - 2
	if nTrigrams <= 64 {
		var slots [128][3]byte
		var used [128]bool
		for i := range nTrigrams {
			t := [3]byte{lower[i], lower[i+1], lower[i+2]}
			if insertTrigramSlot(&slots, &used, t) {
				if err := visit(t); err != nil {
					return err
				}
			}
		}
		return nil
	}
	seen := make(map[[3]byte]struct{}, nTrigrams)
	for i := range nTrigrams {
		t := [3]byte{lower[i], lower[i+1], lower[i+2]}
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		if err := visit(t); err != nil {
			return err
		}
	}
	return nil
}

func insertTrigramSlot(slots *[128][3]byte, used *[128]bool, t [3]byte) bool {
	h := (uint(t[0])*131+uint(t[1]))*131 + uint(t[2])
	idx := h & 127
	for {
		if !used[idx] {
			used[idx] = true
			slots[idx] = t
			return true
		}
		if slots[idx] == t {
			return false
		}
		idx = (idx + 1) & 127
	}
}

// VisitTextIndexKeysForRow invokes visit for each distinct trigram key produced
// for row in a full-text index. The key slice passed to visit is backed by a
// stack buffer and is valid only until visit returns.
func VisitTextIndexKeysForRow(
	v View,
	idx IndexMeta,
	row []any,
	rowID page.RowID,
	visit func(key []byte) error,
) error {
	var key [textIndexKeySize]byte
	_ = rowID.Encode(key[4:])
	for ordinal, col := range idx.Columns {
		val, _, err := v.ResolveIndexedValue(row, col, nil)
		if err != nil {
			return err
		}
		s, ok := val.(string)
		if !ok {
			continue
		}
		key[0] = byte(ordinal)
		if err := visitTrigrams(s, func(t [3]byte) error {
			copy(key[1:4], t[:])
			return visit(key[:])
		}); err != nil {
			return err
		}
	}
	return nil
}

// TextIndexKeysForRow returns the trigram keys a full-text index sees for a
// row: one key per distinct trigram of each indexed column's text value, tagged
// with the column's ordinal. A NULL or non-text value contributes no keys, so
// the row is excluded from that column by contract.
func TextIndexKeysForRow(v View, idx IndexMeta, row []any, rowID page.RowID) ([][]byte, error) {
	type stagedKey struct {
		ord byte
		tri [3]byte
	}
	var stack [64]stagedKey
	collected := stack[:0]

	var enc [page.RowIDSize]byte
	_ = rowID.Encode(enc[:])

	for ordinal, col := range idx.Columns {
		val, _, err := v.ResolveIndexedValue(row, col, nil)
		if err != nil {
			return nil, err
		}
		s, ok := val.(string)
		if !ok {
			continue
		}
		ord := byte(ordinal)
		_ = visitTrigrams(s, func(t [3]byte) error {
			collected = append(collected, stagedKey{ord: ord, tri: t})
			return nil
		})
	}
	if len(collected) == 0 {
		return nil, nil
	}

	slab := make([]byte, len(collected)*textIndexKeySize)
	keys := make([][]byte, len(collected))
	for i, sk := range collected {
		off := i * textIndexKeySize
		entry := slab[off : off+textIndexKeySize : off+textIndexKeySize]
		entry[0] = sk.ord
		copy(entry[1:4], sk.tri[:])
		copy(entry[4:], enc[:])
		keys[i] = entry
	}
	return keys, nil
}
