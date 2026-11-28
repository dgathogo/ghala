package exec

import "bytes"

// joinHashTable is a flat chained hash table mapping encoded join keys to
// build-side row indices. It replaces map[string][]int so building a hash join
// allocates no Go map buckets, no per-key string copies, and no per-key []int
// bucket slices, and its backing arrays are retained across Close/Init for
// cached plans. All stored slices hold value types (int32, uint64, byte), so
// the GC never scans them.
type joinHashTable struct {
	heads []int32
	mask  uint64
	next  []int32

	hashes   []uint64
	keyArena []byte
	keyOff   []int32
	keyLen   []int32
	nonNull  int
}

// reset clears recorded entries while retaining backing arrays for reuse on
// the next Init.
func (ht *joinHashTable) reset(expectedRows int) {
	ht.hashes = ht.hashes[:0]
	ht.keyArena = ht.keyArena[:0]
	ht.keyOff = ht.keyOff[:0]
	ht.keyLen = ht.keyLen[:0]
	ht.next = ht.next[:0]
	ht.nonNull = 0
	if expectedRows > 0 {
		if cap(ht.hashes) < expectedRows {
			ht.hashes = make([]uint64, 0, expectedRows)
		}
		if cap(ht.keyOff) < expectedRows {
			ht.keyOff = make([]int32, 0, expectedRows)
		}
		if cap(ht.keyLen) < expectedRows {
			ht.keyLen = make([]int32, 0, expectedRows)
		}
	}
}

// record stores the encoded key for the next build row. A NULL-keyed row
// (valid == false) is recorded with keyLen == -1 so it stays aligned with
// buildRows without entering any hash chain.
func (ht *joinHashTable) record(key []byte, valid bool) {
	if !valid {
		ht.hashes = append(ht.hashes, 0)
		ht.keyOff = append(ht.keyOff, 0)
		ht.keyLen = append(ht.keyLen, -1)
		return
	}
	off := int32(len(ht.keyArena))
	ht.keyArena = append(ht.keyArena, key...)
	ht.hashes = append(ht.hashes, hashJoinKey(key))
	ht.keyOff = append(ht.keyOff, off)
	ht.keyLen = append(ht.keyLen, int32(len(key)))
	ht.nonNull++
}

// build sizes the bucket head array from the recorded non-NULL count and links
// all non-NULL entries into chains in original build-row order.
func (ht *joinHashTable) build() {
	n := len(ht.keyLen)
	if ht.nonNull == 0 {
		ht.heads = ht.heads[:0]
		ht.mask = 0
		ht.next = ht.next[:0]
		return
	}
	size := nextPow2(max(16, ht.nonNull*2))
	if cap(ht.heads) < size {
		ht.heads = make([]int32, size)
	} else {
		ht.heads = ht.heads[:size]
	}
	for i := range ht.heads {
		ht.heads[i] = -1
	}
	ht.mask = uint64(size - 1)

	if cap(ht.next) < n {
		ht.next = make([]int32, n)
	} else {
		ht.next = ht.next[:n]
	}
	// Insert in reverse build order so walking heads[bucket] -> next[i] yields
	// duplicate keys in their original build-row order.
	for i := n - 1; i >= 0; i-- {
		if ht.keyLen[i] < 0 {
			ht.next[i] = -1
			continue
		}
		b := ht.hashes[i] & ht.mask
		ht.next[i] = ht.heads[b]
		ht.heads[b] = int32(i)
	}
}

// first returns the head build-row index of the bucket for hash h, or -1 if the
// table is empty or the bucket has no entries.
func (ht *joinHashTable) first(h uint64) int32 {
	if len(ht.heads) == 0 {
		return -1
	}
	return ht.heads[h&ht.mask]
}

// matches reports whether build row i's stored key equals probeKey.
func (ht *joinHashTable) matches(i int, probeHash uint64, probeKey []byte) bool {
	if ht.hashes[i] != probeHash {
		return false
	}
	off := int(ht.keyOff[i])
	l := int(ht.keyLen[i])
	return l == len(probeKey) && bytes.Equal(ht.keyArena[off:off+l], probeKey)
}

// hashJoinKey computes a 64-bit FNV-1a hash over an encoded join key.
func hashJoinKey(key []byte) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for _, b := range key {
		h ^= uint64(b)
		h *= prime64
	}
	return h
}

// nextPow2 returns the smallest power of two >= n.
func nextPow2(n int) int {
	p := 1
	for p < n {
		p <<= 1
	}
	return p
}
