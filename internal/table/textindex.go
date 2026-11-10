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

// textIndexKey builds the tree key for one trigram of one row in one indexed
// column: the column's ordinal within the index (1 byte), the 3 trigram bytes,
// then the row's 8-byte RowID. The ordinal scopes a trigram to its column, so a
// query on one column never matches another column's trigrams; the RowID makes
// each entry unique, so a row's trigrams can be deleted surgically (the tree's
// Delete removes every entry sharing a key).
func textIndexKey(colOrdinal int, t [3]byte, rowID page.RowID) []byte {
	key := make([]byte, 1+3+page.RowIDSize)
	key[0] = byte(colOrdinal)
	copy(key[1:], t[:])
	_ = rowID.Encode(key[4:])
	return key
}

// TextIndexKeysForRow returns the trigram keys a full-text index sees for a
// row: one key per distinct trigram of each indexed column's text value, tagged
// with the column's ordinal. A NULL or non-text value contributes no keys, so
// the row is excluded from that column by contract.
func TextIndexKeysForRow(v View, idx IndexMeta, row []any, rowID page.RowID) ([][]byte, error) {
	var keys [][]byte
	for ordinal, col := range idx.Columns {
		val, _, err := v.ResolveIndexedValue(row, col, nil)
		if err != nil {
			return nil, err
		}
		s, ok := val.(string)
		if !ok {
			continue
		}
		for _, t := range TextTrigrams(s) {
			keys = append(keys, textIndexKey(ordinal, t, rowID))
		}
	}
	return keys, nil
}
