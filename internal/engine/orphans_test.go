package engine

import "testing"

// TestRederiveOrphans pins the orphan re-derivation bounds. A corrupt header
// watermark must not turn reopen into a huge sweep: pages beyond the file's
// actual page count do not exist and are never re-derived as orphans.
func TestRederiveOrphans(t *testing.T) {
	tests := []struct {
		name       string
		watermark  uint32
		pageCount  uint32
		referenced map[uint32]struct{}
		want       []uint32
	}{
		{
			name:      "watermark at or below the first root page yields nothing",
			watermark: firstRootPageID,
			pageCount: 20,
			want:      nil,
		},
		{
			name:      "huge watermark is bounded by the file page count",
			watermark: 1 << 31,
			pageCount: 20,
			want:      []uint32{7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19},
		},
		{
			name:       "referenced pages are excluded",
			watermark:  12,
			pageCount:  20,
			referenced: map[uint32]struct{}{8: {}, 10: {}},
			want:       []uint32{7, 9, 11},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := rederiveOrphans(tt.watermark, tt.pageCount, tt.referenced)
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("got %v, want %v", got, tt.want)
				}
			}
		})
	}
}
