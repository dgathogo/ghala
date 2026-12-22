package ghala

import (
	"bytes"

	"ghala.dev/internal/db"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
)

// InspectOption configures offline forensic inspection helpers (InspectHeader, InspectWAL,
// InspectPage, InspectFreelist).
type InspectOption interface {
	apply(*pager.InspectOptions)
}

type inspectOptionFunc func(*pager.InspectOptions)

func (f inspectOptionFunc) apply(o *pager.InspectOptions) {
	f(o)
}

// WithInspectKey supplies the 32-byte AES-256-GCM key used to unseal encrypted pages/slots.
func WithInspectKey(key []byte) InspectOption {
	cloned := bytes.Clone(key)
	return inspectOptionFunc(func(o *pager.InspectOptions) {
		o.EncryptionKey = bytes.Clone(cloned)
	})
}

// WithInspectRawBase ignores any transient <db>.vacuum-tmp image and inspects <db> directly.
func WithInspectRawBase(raw bool) InspectOption {
	return inspectOptionFunc(func(o *pager.InspectOptions) {
		o.RawBase = raw
	})
}

// WithInspectBaseOnly ignores uncheckpointed <db>-wal frames and inspects only the base image.
func WithInspectBaseOnly(baseOnly bool) InspectOption {
	return inspectOptionFunc(func(o *pager.InspectOptions) {
		o.BaseOnly = baseOnly
	})
}

// SuperblockMetaInspect mirrors mutable Page 0 metadata fields decoded during inspection.
type SuperblockMetaInspect struct {
	MetaSeq                 uint64 `json:"meta_seq"`
	CheckpointLSN           uint64 `json:"checkpoint_lsn"`
	WALGeneration           uint64 `json:"wal_generation"`
	TotalPages              uint32 `json:"total_pages"`
	SchemaRootPageID        uint32 `json:"schema_root_page_id"`
	SchemaEpoch             uint64 `json:"schema_epoch"`
	FreeListHead            uint32 `json:"freelist_head"`
	FreeListTotalPages      uint32 `json:"freelist_total_pages"`
	EncryptedPageWrites     uint64 `json:"encrypted_page_writes"`
	DynamicReadCompatFlags  uint64 `json:"dynamic_read_compat_flags"`
	DynamicWriteCompatFlags uint64 `json:"dynamic_write_compat_flags"`
}

// SuperblockSlotInspect summarizes one ping-pong superblock slot on Page 0.
type SuperblockSlotInspect struct {
	SlotIndex int                    `json:"slot_index"`
	Valid     bool                   `json:"valid"`
	Error     string                 `json:"error,omitempty"`
	Meta      *SuperblockMetaInspect `json:"meta,omitempty"`
}

// SuperblockInspect summarizes Page 0 prefix and slot verification without exposing keys or KDFSalt.
type SuperblockInspect struct {
	Magic                string                   `json:"magic"`
	MagicValid           bool                     `json:"magic_valid"`
	PrefixCRCValid       bool                     `json:"prefix_crc_valid"`
	FormatMajor          uint16                   `json:"format_major"`
	PageSize             uint16                   `json:"page_size"`
	ReservedBytesPerPage uint16                   `json:"reserved_bytes_per_page"`
	HeaderFlags          uint16                   `json:"header_flags"`
	ReadCompatFlags      uint32                   `json:"read_compat_flags"`
	WriteCompatFlags     uint32                   `json:"write_compat_flags"`
	DBSalt               uint64                   `json:"db_salt"`
	Encrypted            bool                     `json:"encrypted"`
	CipherSuite          uint32                   `json:"cipher_suite"`
	KDFParams            uint32                   `json:"kdf_params"`
	Decrypted            bool                     `json:"decrypted"`
	ActiveSlot           int                      `json:"active_slot"` // -1 when no active slot was decoded
	Slots                [2]SuperblockSlotInspect `json:"slots"`
	ActiveMeta           *SuperblockMetaInspect   `json:"active_meta,omitempty"`
	Error                string                   `json:"error,omitempty"`
}

// HeaderInspectReport holds read-only Page 0 inspection output from InspectHeader.
type HeaderInspectReport struct {
	FileSizeBytes  int64             `json:"file_size_bytes"`
	FromVacuumTemp bool              `json:"from_vacuum_temp"`
	Superblock     SuperblockInspect `json:"superblock"`
}

// WALHeaderSlotInspect describes one 48-byte ping-pong header slot in <db>-wal.
type WALHeaderSlotInspect struct {
	SlotIndex         int    `json:"slot_index"`
	Valid             bool   `json:"valid"`
	Error             string `json:"error,omitempty"`
	Flags             uint32 `json:"flags"`
	WALGeneration     uint64 `json:"wal_generation"`
	BaseCheckpointLSN uint64 `json:"base_checkpoint_lsn"`
}

// WALInspectReport summarizes read-only <db>-wal inspection output from InspectWAL.
type WALInspectReport struct {
	Exists              bool                    `json:"exists"`
	SizeBytes           int64                   `json:"size_bytes"`
	FromVacuumTemp      bool                    `json:"from_vacuum_temp"`
	HeaderSlots         [2]WALHeaderSlotInspect `json:"header_slots"`
	ActiveWALGeneration uint64                  `json:"active_wal_generation"`
	BaseWALGeneration   uint64                  `json:"base_wal_generation"`
	StaleGeneration     bool                    `json:"stale_generation"`
	TotalFrames         int                     `json:"total_frames"`
	CommittedTxCount    int                     `json:"committed_tx_count"`
	CommittedPageFrames int                     `json:"committed_page_frames"`
	AbortedTxCount      int                     `json:"aborted_tx_count"`
	UncommittedFrames   int                     `json:"uncommitted_frames"`
	TornTailOffset      int64                   `json:"torn_tail_offset"`
	MaxCommittedLSN     uint64                  `json:"max_committed_lsn"`
	KeylessWarning      string                  `json:"keyless_warning,omitempty"`
	Errors              []string                `json:"errors,omitempty"`
}

// SlottedHeaderInspect describes a B+Tree page header.
type SlottedHeaderInspect struct {
	CellCount      uint16 `json:"cell_count"`
	ContentStart   uint16 `json:"content_start"`
	FragFree       uint16 `json:"frag_free"`
	PrevLeaf       uint32 `json:"prev_leaf,omitempty"`
	NextLeaf       uint32 `json:"next_leaf,omitempty"`
	RightmostChild uint32 `json:"rightmost_child,omitempty"`
}

// ChainHeaderInspect describes an overflow or FTS chain page header.
type ChainHeaderInspect struct {
	NextPageID uint32 `json:"next_page_id"`
	ChunkBytes uint16 `json:"chunk_bytes"`
	ChainSeq   uint32 `json:"chain_seq"`
}

// FreeListHeaderInspect describes a freelist trunk page header.
type FreeListHeaderInspect struct {
	NextTrunk  uint32 `json:"next_trunk"`
	EntryCount uint32 `json:"entry_count"`
}

// PageInspect summarizes one non-superblock page envelope and TypeHeader.
type PageInspect struct {
	PageID           uint32                 `json:"page_id"`
	Kind             uint8                  `json:"kind"`
	KindName         string                 `json:"kind_name"`
	Flags            uint8                  `json:"flags"`
	EnvelopeReserved uint16                 `json:"envelope_reserved"`
	Encrypted        bool                   `json:"encrypted"`
	AEADVerified     bool                   `json:"aead_verified"`
	CRCValid         bool                   `json:"crc_valid"`
	ReservedTailZero bool                   `json:"reserved_tail_zero"`
	PageLSN          uint64                 `json:"page_lsn"`
	UsableSize       int                    `json:"usable_size"`
	Slotted          *SlottedHeaderInspect  `json:"slotted,omitempty"`
	Chain            *ChainHeaderInspect    `json:"chain,omitempty"`
	FreeList         *FreeListHeaderInspect `json:"freelist,omitempty"`
	Error            string                 `json:"error,omitempty"`
}

// PageInspectReport summarizes read-only page inspection output from InspectPage.
type PageInspectReport struct {
	Source         string      `json:"source"`
	FromVacuumTemp bool        `json:"from_vacuum_temp"`
	WALOffset      int64       `json:"wal_offset"`
	WALLSN         uint64      `json:"wal_lsn"`
	Page           PageInspect `json:"page"`
}

// FreeListTrunkInspect summarizes one freelist trunk page.
type FreeListTrunkInspect struct {
	PageID     uint32 `json:"page_id"`
	NextTrunk  uint32 `json:"next_trunk"`
	EntryCount uint32 `json:"entry_count"`
	Source     string `json:"source"`
}

// FreelistInspectReport summarizes read-only freelist chain inspection output from InspectFreelist.
type FreelistInspectReport struct {
	FromVacuumTemp     bool                   `json:"from_vacuum_temp"`
	Source             string                 `json:"source"`
	FreeListHead       uint32                 `json:"freelist_head"`
	FreeListTotalPages uint32                 `json:"freelist_total_pages"`
	CountedFreePages   uint32                 `json:"counted_free_pages"`
	TrunkCount         int                    `json:"trunk_count"`
	Trunks             []FreeListTrunkInspect `json:"trunks,omitempty"`
	MatchesMetaTotal   bool                   `json:"matches_meta_total"`
	Issues             []string               `json:"issues,omitempty"`
}

func buildInspectOptions(opts []InspectOption) pager.InspectOptions {
	cfg := pager.InspectOptions{FS: vfs.NewOSFS()}
	for _, opt := range opts {
		if opt != nil {
			prevKey := cfg.EncryptionKey
			opt.apply(&cfg)
			if len(prevKey) > 0 && (len(cfg.EncryptionKey) == 0 || &prevKey[0] != &cfg.EncryptionKey[0]) {
				clear(prevKey)
			}
		}
	}
	return cfg
}

func mapInspectError(err error) error {
	if err == nil {
		return nil
	}
	norm := db.NormalizeError(err)
	return mapError(norm)
}

// InspectHeader inspects Page 0 of path strictly read-only without WAL replay or writes.
// When Page 0 verification fails after reading the file header, the returned report retains
// partial metadata alongside the error; on pre-decode failures, Superblock.ActiveSlot is -1.
func InspectHeader(path string, opts ...InspectOption) (HeaderInspectReport, error) {
	cfg := buildInspectOptions(opts)
	defer clear(cfg.EncryptionKey)
	raw, err := pager.InspectHeader(cfg.FS, path, cfg)
	rep := HeaderInspectReport{
		FileSizeBytes:  raw.FileSizeBytes,
		FromVacuumTemp: raw.FromVacuumTemp,
		Superblock:     convertSuperblockInspect(raw.Superblock),
	}
	if err != nil {
		if !rep.Superblock.Slots[0].Valid && !rep.Superblock.Slots[1].Valid && rep.Superblock.ActiveMeta == nil {
			rep.Superblock.ActiveSlot = -1
		}
		return rep, mapInspectError(err)
	}
	return rep, nil
}

// InspectWAL inspects <path>-wal headers, frames, and TxDigests strictly read-only.
func InspectWAL(path string, opts ...InspectOption) (WALInspectReport, error) {
	cfg := buildInspectOptions(opts)
	defer clear(cfg.EncryptionKey)
	raw, err := pager.InspectWAL(cfg.FS, path, cfg)
	if err != nil {
		return WALInspectReport{}, mapInspectError(err)
	}
	return convertWALInspectReport(raw), nil
}

// InspectPage inspects pageID in path strictly read-only, rejecting page 0.
func InspectPage(path string, pageID uint32, opts ...InspectOption) (PageInspectReport, error) {
	cfg := buildInspectOptions(opts)
	defer clear(cfg.EncryptionKey)
	raw, err := pager.InspectPage(cfg.FS, path, page.ID(pageID), cfg)
	if err != nil {
		return PageInspectReport{}, mapInspectError(err)
	}
	return convertPageInspectReport(raw), nil
}

// InspectFreelist walks the Format v1 freelist trunk chain of path strictly read-only.
func InspectFreelist(path string, opts ...InspectOption) (FreelistInspectReport, error) {
	cfg := buildInspectOptions(opts)
	defer clear(cfg.EncryptionKey)
	raw, err := pager.InspectFreelist(cfg.FS, path, cfg)
	if err != nil {
		return FreelistInspectReport{}, mapInspectError(err)
	}
	return convertFreelistInspectReport(raw), nil
}

func convertSuperblockMetaInspect(m *page.SuperblockMeta) *SuperblockMetaInspect {
	if m == nil {
		return nil
	}
	return &SuperblockMetaInspect{
		MetaSeq:                 m.MetaSeq,
		CheckpointLSN:           m.CheckpointLSN,
		WALGeneration:           m.WALGeneration,
		TotalPages:              m.TotalPages,
		SchemaRootPageID:        uint32(m.SchemaRootPageID),
		SchemaEpoch:             m.SchemaEpoch,
		FreeListHead:            uint32(m.FreeListHead),
		FreeListTotalPages:      m.FreeListTotalPages,
		EncryptedPageWrites:     m.EncryptedPageWrites,
		DynamicReadCompatFlags:  m.DynamicReadCompatFlags,
		DynamicWriteCompatFlags: m.DynamicWriteCompatFlags,
	}
}

func convertSuperblockInspect(s page.SuperblockInspect) SuperblockInspect {
	var slots [2]SuperblockSlotInspect
	for i := range slots {
		slots[i] = SuperblockSlotInspect{
			SlotIndex: s.Slots[i].SlotIndex,
			Valid:     s.Slots[i].Valid,
			Error:     s.Slots[i].Error,
			Meta:      convertSuperblockMetaInspect(s.Slots[i].Meta),
		}
	}
	return SuperblockInspect{
		Magic:                s.Magic,
		MagicValid:           s.MagicValid,
		PrefixCRCValid:       s.PrefixCRCValid,
		FormatMajor:          s.FormatMajor,
		PageSize:             s.PageSize,
		ReservedBytesPerPage: s.ReservedBytesPerPage,
		HeaderFlags:          s.HeaderFlags,
		ReadCompatFlags:      s.ReadCompatFlags,
		WriteCompatFlags:     s.WriteCompatFlags,
		DBSalt:               s.DBSalt,
		Encrypted:            s.Encrypted,
		CipherSuite:          s.CipherSuite,
		KDFParams:            s.KDFParams,
		Decrypted:            s.Decrypted,
		ActiveSlot:           s.ActiveSlot,
		Slots:                slots,
		ActiveMeta:           convertSuperblockMetaInspect(s.ActiveMeta),
		Error:                s.Error,
	}
}

func convertWALInspectReport(w pager.WALInspectReport) WALInspectReport {
	var slots [2]WALHeaderSlotInspect
	for i := range slots {
		slots[i] = WALHeaderSlotInspect{
			SlotIndex:         w.HeaderSlots[i].SlotIndex,
			Valid:             w.HeaderSlots[i].Valid,
			Error:             w.HeaderSlots[i].Error,
			Flags:             w.HeaderSlots[i].Flags,
			WALGeneration:     w.HeaderSlots[i].WALGeneration,
			BaseCheckpointLSN: w.HeaderSlots[i].BaseCheckpointLSN,
		}
	}
	return WALInspectReport{
		Exists:              w.Exists,
		SizeBytes:           w.SizeBytes,
		FromVacuumTemp:      w.FromVacuumTemp,
		HeaderSlots:         slots,
		ActiveWALGeneration: w.ActiveWALGeneration,
		BaseWALGeneration:   w.BaseWALGeneration,
		StaleGeneration:     w.StaleGeneration,
		TotalFrames:         w.TotalFrames,
		CommittedTxCount:    w.CommittedTxCount,
		CommittedPageFrames: w.CommittedPageFrames,
		AbortedTxCount:      w.AbortedTxCount,
		UncommittedFrames:   w.UncommittedFrames,
		TornTailOffset:      w.TornTailOffset,
		MaxCommittedLSN:     w.MaxCommittedLSN,
		KeylessWarning:      w.KeylessWarning,
		Errors:              w.Errors,
	}
}

func convertPageInspectReport(r pager.PageInspectReport) PageInspectReport {
	out := PageInspectReport{
		Source:         r.Source,
		FromVacuumTemp: r.FromVacuumTemp,
		WALOffset:      r.WALOffset,
		WALLSN:         r.WALLSN,
		Page: PageInspect{
			PageID:           uint32(r.Page.PageID),
			Kind:             uint8(r.Page.Kind),
			KindName:         r.Page.KindName,
			Flags:            r.Page.Flags,
			EnvelopeReserved: r.Page.EnvelopeReserved,
			Encrypted:        r.Page.Encrypted,
			AEADVerified:     r.Page.AEADVerified,
			CRCValid:         r.Page.CRCValid,
			ReservedTailZero: r.Page.ReservedTailZero,
			PageLSN:          r.Page.PageLSN,
			UsableSize:       r.Page.UsableSize,
			Error:            r.Page.Error,
		},
	}
	if r.Page.Slotted != nil {
		out.Page.Slotted = &SlottedHeaderInspect{
			CellCount:      r.Page.Slotted.CellCount,
			ContentStart:   r.Page.Slotted.ContentStart,
			FragFree:       r.Page.Slotted.FragFree,
			PrevLeaf:       uint32(r.Page.Slotted.PrevLeaf),
			NextLeaf:       uint32(r.Page.Slotted.NextLeaf),
			RightmostChild: uint32(r.Page.Slotted.RightmostChild),
		}
	}
	if r.Page.Chain != nil {
		out.Page.Chain = &ChainHeaderInspect{
			NextPageID: uint32(r.Page.Chain.NextPageID),
			ChunkBytes: r.Page.Chain.ChunkBytes,
			ChainSeq:   r.Page.Chain.ChainSeq,
		}
	}
	if r.Page.FreeList != nil {
		out.Page.FreeList = &FreeListHeaderInspect{
			NextTrunk:  uint32(r.Page.FreeList.NextTrunk),
			EntryCount: r.Page.FreeList.EntryCount,
		}
	}
	return out
}

func convertFreelistInspectReport(f pager.FreelistInspectReport) FreelistInspectReport {
	out := FreelistInspectReport{
		FromVacuumTemp:     f.FromVacuumTemp,
		Source:             f.Source,
		FreeListHead:       uint32(f.FreeListHead),
		FreeListTotalPages: f.FreeListTotalPages,
		CountedFreePages:   f.CountedFreePages,
		TrunkCount:         f.TrunkCount,
		MatchesMetaTotal:   f.MatchesMetaTotal,
		Issues:             f.Issues,
	}
	if len(f.Trunks) > 0 {
		out.Trunks = make([]FreeListTrunkInspect, len(f.Trunks))
		for i, t := range f.Trunks {
			out.Trunks[i] = FreeListTrunkInspect{
				PageID:     uint32(t.PageID),
				NextTrunk:  uint32(t.NextTrunk),
				EntryCount: t.EntryCount,
				Source:     t.Source,
			}
		}
	}
	return out
}
