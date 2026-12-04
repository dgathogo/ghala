package table

import (
	"cmp"
	"encoding/binary"
	"slices"
	"strings"
	"unicode/utf8"

	"ghala.dev/internal/page"
)

const textIndexKeySize = 1 + 3 + page.RowIDSize

func encodeTextRowID(dst []byte, rowID page.RowID) {
	binary.BigEndian.PutUint64(dst[:page.RowIDSize], uint64(rowID))
}

func textIndexKey(colOrdinal int, t [3]byte, rowID page.RowID) []byte {
	key := make([]byte, textIndexKeySize)
	key[0] = byte(colOrdinal)
	copy(key[1:], t[:])
	encodeTextRowID(key[4:], rowID)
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
	encodeTextRowID(key[4:], rowID)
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

type stagedTextKey struct {
	ord byte
	tri [3]byte
}

func cmpTrigram(a, b [3]byte) int {
	if a[0] != b[0] {
		return cmp.Compare(a[0], b[0])
	}
	if a[1] != b[1] {
		return cmp.Compare(a[1], b[1])
	}
	return cmp.Compare(a[2], b[2])
}

func collectTrigramsInto(dst [][3]byte, s string) [][3]byte {
	_ = visitTrigrams(s, func(t [3]byte) error {
		dst = append(dst, t)
		return nil
	})
	return dst
}

func materializeTextKeys(staged []stagedTextKey, rowID page.RowID) [][]byte {
	if len(staged) == 0 {
		return nil
	}
	var enc [page.RowIDSize]byte
	encodeTextRowID(enc[:], rowID)

	slab := make([]byte, len(staged)*textIndexKeySize)
	keys := make([][]byte, len(staged))
	for i, sk := range staged {
		off := i * textIndexKeySize
		entry := slab[off : off+textIndexKeySize : off+textIndexKeySize]
		entry[0] = sk.ord
		copy(entry[1:4], sk.tri[:])
		copy(entry[4:], enc[:])
		keys[i] = entry
	}
	return keys
}

// TextIndexKeysForRow returns the trigram keys a full-text index sees for a
// row: one key per distinct trigram of each indexed column's text value, tagged
// with the column's ordinal. A NULL or non-text value contributes no keys, so
// the row is excluded from that column by contract.
func TextIndexKeysForRow(v View, idx IndexMeta, row []any, rowID page.RowID) ([][]byte, error) {
	var stack [64]stagedTextKey
	collected := stack[:0]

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
			collected = append(collected, stagedTextKey{ord: ord, tri: t})
			return nil
		})
	}
	return materializeTextKeys(collected, rowID), nil
}

// TextIndexDiffForRow computes the minimal trigram keys to delete and insert
// when updating oldRow to newRow for rowID. Unchanged columns are skipped
// without extracting trigrams, and changed columns emit only the symmetric
// difference of their distinct trigram sets.
func TextIndexDiffForRow(
	v View,
	idx IndexMeta,
	oldRow, newRow []any,
	rowID page.RowID,
) (delKeys, insKeys [][]byte, err error) {
	var delStack, insStack [64]stagedTextKey
	delStaged := delStack[:0]
	insStaged := insStack[:0]

	var oldTriStack, newTriStack [64][3]byte
	for ordinal, col := range idx.Columns {
		oldVal, _, oerr := v.ResolveIndexedValue(oldRow, col, nil)
		if oerr != nil {
			return nil, nil, oerr
		}
		newVal, _, nerr := v.ResolveIndexedValue(newRow, col, nil)
		if nerr != nil {
			return nil, nil, nerr
		}
		oldStr, oldOK := oldVal.(string)
		newStr, newOK := newVal.(string)
		if (!oldOK && !newOK) || (oldOK && newOK && oldStr == newStr) {
			continue
		}

		ord := byte(ordinal)
		if !oldOK {
			_ = visitTrigrams(newStr, func(t [3]byte) error {
				insStaged = append(insStaged, stagedTextKey{ord: ord, tri: t})
				return nil
			})
			continue
		}
		if !newOK {
			_ = visitTrigrams(oldStr, func(t [3]byte) error {
				delStaged = append(delStaged, stagedTextKey{ord: ord, tri: t})
				return nil
			})
			continue
		}

		oldTris := collectTrigramsInto(oldTriStack[:0], oldStr)
		newTris := collectTrigramsInto(newTriStack[:0], newStr)
		slices.SortFunc(oldTris, cmpTrigram)
		slices.SortFunc(newTris, cmpTrigram)

		i, j := 0, 0
		for i < len(oldTris) && j < len(newTris) {
			c := cmpTrigram(oldTris[i], newTris[j])
			switch {
			case c < 0:
				delStaged = append(delStaged, stagedTextKey{ord: ord, tri: oldTris[i]})
				i++
			case c > 0:
				insStaged = append(insStaged, stagedTextKey{ord: ord, tri: newTris[j]})
				j++
			default:
				i++
				j++
			}
		}
		for ; i < len(oldTris); i++ {
			delStaged = append(delStaged, stagedTextKey{ord: ord, tri: oldTris[i]})
		}
		for ; j < len(newTris); j++ {
			insStaged = append(insStaged, stagedTextKey{ord: ord, tri: newTris[j]})
		}
	}

	if len(delStaged) == 0 && len(insStaged) == 0 {
		return nil, nil, nil
	}
	return materializeTextKeys(delStaged, rowID), materializeTextKeys(insStaged, rowID), nil
}
