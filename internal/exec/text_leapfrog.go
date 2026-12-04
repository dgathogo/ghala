package exec

import (
	"context"
	"encoding/binary"
	"fmt"

	"ghala.dev/internal/index"
	"ghala.dev/internal/page"
)

type leapfrogCursor struct {
	cur index.PrefixCursor
	tri [3]byte
}

// leapfrogTextColumn intersects all trigram posting lists for a single indexed
// column ordinal using k-way leapfrog Seek over Big-Endian RowID suffixes. The
// returned RowID slice is sorted ascending and deduplicated.
func leapfrogTextColumn(
	ctx context.Context,
	dst []page.RowID,
	tree *index.Tree,
	ordinal int,
	trigrams [][3]byte,
) ([]page.RowID, error) {
	out := dst[:0]
	if tree == nil || len(trigrams) == 0 {
		return out, nil
	}
	if ordinal < 0 || ordinal > 255 {
		return out, fmt.Errorf("text index column ordinal %d out of range [0, 255]", ordinal)
	}

	if len(trigrams) == 1 {
		lo := [4]byte{byte(ordinal), trigrams[0][0], trigrams[0][1], trigrams[0][2]}
		var hiBuf [4]byte
		hi := prefixUpperBoundInto(hiBuf[:0], lo[:])
		var cur index.PrefixCursor
		if err := tree.InitPrefixCursor(&cur, lo[:], hi); err != nil {
			return nil, err
		}
		for steps := 0; cur.Valid(); steps++ {
			if steps&255 == 0 {
				if err := CheckContext(ctx); err != nil {
					return nil, err
				}
			}
			rid := cur.RowID()
			if len(out) == 0 || out[len(out)-1] != rid {
				out = append(out, rid)
			}
			if err := cur.Next(); err != nil {
				return nil, err
			}
		}
		return out, nil
	}

	k := len(trigrams)
	var stack [16]leapfrogCursor
	var lc []leapfrogCursor
	if k <= len(stack) {
		lc = stack[:k]
	} else {
		lc = make([]leapfrogCursor, k)
	}

	var lo [4]byte
	var hiBuf [4]byte
	lo[0] = byte(ordinal)
	for i, t := range trigrams {
		copy(lo[1:4], t[:])
		lc[i].tri = t
		hi := prefixUpperBoundInto(hiBuf[:0], lo[:])
		if err := tree.InitPrefixCursor(&lc[i].cur, lo[:], hi); err != nil {
			return nil, err
		}
		if !lc[i].cur.Valid() {
			return out, nil
		}
	}

	// Insertion sort cursors by current RowID so cyclic leapfrog invariants hold.
	for i := 1; i < k; i++ {
		v := lc[i]
		rid := v.cur.RowID()
		j := i - 1
		for j >= 0 && lc[j].cur.RowID() > rid {
			lc[j+1] = lc[j]
			j--
		}
		lc[j+1] = v
	}

	p := 0
	maxID := lc[k-1].cur.RowID()
	var target [12]byte
	target[0] = byte(ordinal)
	for steps := 0; ; steps++ {
		if steps&255 == 0 {
			if err := CheckContext(ctx); err != nil {
				return nil, err
			}
		}
		curID := lc[p].cur.RowID()
		if curID == maxID {
			if len(out) == 0 || out[len(out)-1] != maxID {
				out = append(out, maxID)
			}
			if err := lc[p].cur.Next(); err != nil {
				return nil, err
			}
			if !lc[p].cur.Valid() {
				return out, nil
			}
			maxID = lc[p].cur.RowID()
		} else {
			copy(target[1:4], lc[p].tri[:])
			binary.BigEndian.PutUint64(target[4:12], uint64(maxID))
			if err := lc[p].cur.Seek(target[:]); err != nil {
				return nil, err
			}
			if !lc[p].cur.Valid() {
				return out, nil
			}
			maxID = lc[p].cur.RowID()
		}
		p++
		if p == k {
			p = 0
		}
	}
}
