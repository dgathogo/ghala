package table

import (
	"strings"

	"github.com/dgathogo/zenithdb/internal/page"
)

// TextTrigrams returns the distinct 3-byte trigrams of s, lowercased. A string
// shorter than 3 bytes yields none. The trigrams are the keys of a full-text
// index: a substring query of at least 3 bytes is answered by intersecting the
// row sets of its trigrams, then re-verified with a substring test.
func TextTrigrams(s string) [][3]byte {
	lower := strings.ToLower(s)
	if len(lower) < 3 {
		return nil
	}
	seen := make(map[[3]byte]struct{}, len(lower))
	out := make([][3]byte, 0, len(lower))
	for i := 0; i+3 <= len(lower); i++ {
		var t [3]byte
		copy(t[:], lower[i:i+3])
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

// textIndexKey builds the tree key for one trigram of one row: the 3 trigram
// bytes followed by the row's 8-byte RowID. Embedding the RowID makes each
// entry unique, so a row's trigrams can be deleted surgically (the tree's
// Delete removes every entry sharing a key).
func textIndexKey(t [3]byte, rowID page.RowID) []byte {
	key := make([]byte, 3+page.RowIDSize)
	copy(key, t[:])
	_ = rowID.Encode(key[3:])
	return key
}

// TextIndexKeysForRow returns the trigram keys a full-text index sees for a
// row's text value. A NULL or non-text value yields no keys, so the row is
// excluded from the index by contract.
func TextIndexKeysForRow(v View, idx IndexMeta, row []any, rowID page.RowID) ([][]byte, error) {
	val, _, err := v.ResolveIndexedValue(row, idx.Columns[0], nil)
	if err != nil {
		return nil, err
	}
	s, ok := val.(string)
	if !ok {
		return nil, nil
	}
	trigrams := TextTrigrams(s)
	if len(trigrams) == 0 {
		return nil, nil
	}
	keys := make([][]byte, len(trigrams))
	for i, t := range trigrams {
		keys[i] = textIndexKey(t, rowID)
	}
	return keys, nil
}
