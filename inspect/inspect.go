// Package inspect provides read-only offline forensic inspection helpers for Ghala database and WAL files.
package inspect

import (
	"bytes"

	"ghala.dev/internal/db"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/vfs"
)

// Option configures offline forensic inspection helpers (Header, WAL, Page, Freelist).
type Option interface {
	apply(*pager.InspectOptions)
}

type optionFunc func(*pager.InspectOptions)

func (f optionFunc) apply(o *pager.InspectOptions) {
	f(o)
}

// WithKey supplies the 32-byte AES-256-GCM key used to unseal encrypted pages/slots.
func WithKey(key []byte) Option {
	cloned := bytes.Clone(key)
	return optionFunc(func(o *pager.InspectOptions) {
		o.EncryptionKey = bytes.Clone(cloned)
	})
}

// WithRawBase ignores any transient <db>.vacuum-tmp image and inspects <db> directly.
func WithRawBase(raw bool) Option {
	return optionFunc(func(o *pager.InspectOptions) {
		o.RawBase = raw
	})
}

// WithBaseOnly ignores uncheckpointed <db>-wal frames and inspects only the base image.
func WithBaseOnly(baseOnly bool) Option {
	return optionFunc(func(o *pager.InspectOptions) {
		o.BaseOnly = baseOnly
	})
}

// SuperblockMeta mirrors mutable Page 0 metadata fields decoded during inspection.
type SuperblockMeta struct {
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

// SuperblockSlot summarizes one ping-pong superblock slot on Page 0.
type SuperblockSlot struct {
	SlotIndex int             `json:"slot_index"`
	Valid     bool            `json:"valid"`
	Error     string          `json:"error,omitempty"`
	Meta      *SuperblockMeta `json:"meta,omitempty"`
}

// Superblock summarizes Page 0 prefix and slot verification without exposing keys or KDFSalt.
type Superblock struct {
	Magic                string            `json:"magic"`
	MagicValid           bool              `json:"magic_valid"`
	PrefixCRCValid       bool              `json:"prefix_crc_valid"`
	FormatMajor          uint16            `json:"format_major"`
	PageSize             uint16            `json:"page_size"`
	ReservedBytesPerPage uint16            `json:"reserved_bytes_per_page"`
	HeaderFlags          uint16            `json:"header_flags"`
	ReadCompatFlags      uint32            `json:"read_compat_flags"`
	WriteCompatFlags     uint32            `json:"write_compat_flags"`
	DBSalt               uint64            `json:"db_salt"`
	Encrypted            bool              `json:"encrypted"`
	CipherSuite          uint32            `json:"cipher_suite"`
	KDFParams            uint32            `json:"kdf_params"`
	Decrypted            bool              `json:"decrypted"`
	ActiveSlot           int               `json:"active_slot"` // -1 when no active slot was decoded
	Slots                [2]SuperblockSlot `json:"slots"`
	ActiveMeta           *SuperblockMeta   `json:"active_meta,omitempty"`
	Error                string            `json:"error,omitempty"`
}

// HeaderReport holds read-only Page 0 inspection output from Header.
type HeaderReport struct {
	FileSizeBytes  int64      `json:"file_size_bytes"`
	FromVacuumTemp bool       `json:"from_vacuum_temp"`
	Superblock     Superblock `json:"superblock"`
}

// WALHeaderSlot describes one 48-byte ping-pong header slot in <db>-wal.
type WALHeaderSlot struct {
	SlotIndex         int    `json:"slot_index"`
	Valid             bool   `json:"valid"`
	Error             string `json:"error,omitempty"`
	Flags             uint32 `json:"flags"`
	WALGeneration     uint64 `json:"wal_generation"`
	BaseCheckpointLSN uint64 `json:"base_checkpoint_lsn"`
}

// WALReport summarizes read-only <db>-wal inspection output from WAL.
type WALReport struct {
	Exists              bool             `json:"exists"`
	SizeBytes           int64            `json:"size_bytes"`
	FromVacuumTemp      bool             `json:"from_vacuum_temp"`
	HeaderSlots         [2]WALHeaderSlot `json:"header_slots"`
	ActiveWALGeneration uint64           `json:"active_wal_generation"`
	BaseWALGeneration   uint64           `json:"base_wal_generation"`
	StaleGeneration     bool             `json:"stale_generation"`
	TotalFrames         int              `json:"total_frames"`
	CommittedTxCount    int              `json:"committed_tx_count"`
	CommittedPageFrames int              `json:"committed_page_frames"`
	AbortedTxCount      int              `json:"aborted_tx_count"`
	UncommittedFrames   int              `json:"uncommitted_frames"`
	TornTailOffset      int64            `json:"torn_tail_offset"`
	MaxCommittedLSN     uint64           `json:"max_committed_lsn"`
	KeylessWarning      string           `json:"keyless_warning,omitempty"`
	Errors              []string         `json:"errors,omitempty"`
}

// SlottedHeader describes a B+Tree page header.
type SlottedHeader struct {
	CellCount      uint16 `json:"cell_count"`
	ContentStart   uint16 `json:"content_start"`
	FragFree       uint16 `json:"frag_free"`
	PrevLeaf       uint32 `json:"prev_leaf,omitempty"`
	NextLeaf       uint32 `json:"next_leaf,omitempty"`
	RightmostChild uint32 `json:"rightmost_child,omitempty"`
}

// ChainHeader describes an overflow or FTS chain page header.
type ChainHeader struct {
	NextPageID uint32 `json:"next_page_id"`
	ChunkBytes uint16 `json:"chunk_bytes"`
	ChainSeq   uint32 `json:"chain_seq"`
}

// FreeListHeader describes a freelist trunk page header.
type FreeListHeader struct {
	NextTrunk  uint32 `json:"next_trunk"`
	EntryCount uint32 `json:"entry_count"`
}

// PageInfo summarizes one non-superblock page envelope and TypeHeader.
type PageInfo struct {
	PageID           uint32          `json:"page_id"`
	Kind             uint8           `json:"kind"`
	KindName         string          `json:"kind_name"`
	Flags            uint8           `json:"flags"`
	EnvelopeReserved uint16          `json:"envelope_reserved"`
	Encrypted        bool            `json:"encrypted"`
	AEADVerified     bool            `json:"aead_verified"`
	CRCValid         bool            `json:"crc_valid"`
	ReservedTailZero bool            `json:"reserved_tail_zero"`
	PageLSN          uint64          `json:"page_lsn"`
	UsableSize       int             `json:"usable_size"`
	Slotted          *SlottedHeader  `json:"slotted,omitempty"`
	Chain            *ChainHeader    `json:"chain,omitempty"`
	FreeList         *FreeListHeader `json:"freelist,omitempty"`
	Error            string          `json:"error,omitempty"`
}

// PageReport summarizes read-only page inspection output from Page.
type PageReport struct {
	Source         string   `json:"source"`
	FromVacuumTemp bool     `json:"from_vacuum_temp"`
	WALOffset      int64    `json:"wal_offset"`
	WALLSN         uint64   `json:"wal_lsn"`
	Page           PageInfo `json:"page"`
}

// FreeListTrunk summarizes one freelist trunk page.
type FreeListTrunk struct {
	PageID     uint32 `json:"page_id"`
	NextTrunk  uint32 `json:"next_trunk"`
	EntryCount uint32 `json:"entry_count"`
	Source     string `json:"source"`
}

// FreelistReport summarizes read-only freelist chain inspection output from Freelist.
type FreelistReport struct {
	FromVacuumTemp     bool            `json:"from_vacuum_temp"`
	Source             string          `json:"source"`
	FreeListHead       uint32          `json:"freelist_head"`
	FreeListTotalPages uint32          `json:"freelist_total_pages"`
	CountedFreePages   uint32          `json:"counted_free_pages"`
	TrunkCount         int             `json:"trunk_count"`
	Trunks             []FreeListTrunk `json:"trunks,omitempty"`
	MatchesMetaTotal   bool            `json:"matches_meta_total"`
	Issues             []string        `json:"issues,omitempty"`
}

func buildOptions(opts []Option) pager.InspectOptions {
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
	return db.NormalizeError(err)
}

// Header inspects Page 0 of path strictly read-only without WAL replay or writes.
// When Page 0 verification fails after reading the file header, the returned report retains
// partial metadata alongside the error; on pre-decode failures, Superblock.ActiveSlot is -1.
func Header(path string, opts ...Option) (HeaderReport, error) {
	cfg := buildOptions(opts)
	defer clear(cfg.EncryptionKey)
	raw, err := pager.InspectHeader(cfg.FS, path, cfg)
	rep := HeaderReport{
		FileSizeBytes:  raw.FileSizeBytes,
		FromVacuumTemp: raw.FromVacuumTemp,
		Superblock:     convertSuperblock(raw.Superblock),
	}
	if err != nil {
		if !rep.Superblock.Slots[0].Valid && !rep.Superblock.Slots[1].Valid && rep.Superblock.ActiveMeta == nil {
			rep.Superblock.ActiveSlot = -1
		}
		return rep, mapInspectError(err)
	}
	return rep, nil
}

// WAL inspects <path>-wal headers, frames, and TxDigests strictly read-only.
func WAL(path string, opts ...Option) (WALReport, error) {
	cfg := buildOptions(opts)
	defer clear(cfg.EncryptionKey)
	raw, err := pager.InspectWAL(cfg.FS, path, cfg)
	if err != nil {
		return WALReport{}, mapInspectError(err)
	}
	return convertWALReport(raw), nil
}

// Page inspects pageID in path strictly read-only, rejecting page 0.
func Page(path string, pageID uint32, opts ...Option) (PageReport, error) {
	cfg := buildOptions(opts)
	defer clear(cfg.EncryptionKey)
	raw, err := pager.InspectPage(cfg.FS, path, page.ID(pageID), cfg)
	if err != nil {
		return PageReport{}, mapInspectError(err)
	}
	return convertPageReport(raw), nil
}

// Freelist walks the Format v1 freelist trunk chain of path strictly read-only.
func Freelist(path string, opts ...Option) (FreelistReport, error) {
	cfg := buildOptions(opts)
	defer clear(cfg.EncryptionKey)
	raw, err := pager.InspectFreelist(cfg.FS, path, cfg)
	if err != nil {
		return FreelistReport{}, mapInspectError(err)
	}
	return convertFreelistReport(raw), nil
}

func convertSuperblockMeta(m *page.SuperblockMeta) *SuperblockMeta {
	if m == nil {
		return nil
	}
	return &SuperblockMeta{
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

func convertSuperblock(s page.SuperblockInspect) Superblock {
	var slots [2]SuperblockSlot
	for i := range slots {
		slots[i] = SuperblockSlot{
			SlotIndex: s.Slots[i].SlotIndex,
			Valid:     s.Slots[i].Valid,
			Error:     s.Slots[i].Error,
			Meta:      convertSuperblockMeta(s.Slots[i].Meta),
		}
	}
	return Superblock{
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
		ActiveMeta:           convertSuperblockMeta(s.ActiveMeta),
		Error:                s.Error,
	}
}

func convertWALReport(w pager.WALInspectReport) WALReport {
	var slots [2]WALHeaderSlot
	for i := range slots {
		slots[i] = WALHeaderSlot{
			SlotIndex:         w.HeaderSlots[i].SlotIndex,
			Valid:             w.HeaderSlots[i].Valid,
			Error:             w.HeaderSlots[i].Error,
			Flags:             w.HeaderSlots[i].Flags,
			WALGeneration:     w.HeaderSlots[i].WALGeneration,
			BaseCheckpointLSN: w.HeaderSlots[i].BaseCheckpointLSN,
		}
	}
	return WALReport{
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

func convertPageReport(r pager.PageInspectReport) PageReport {
	out := PageReport{
		Source:         r.Source,
		FromVacuumTemp: r.FromVacuumTemp,
		WALOffset:      r.WALOffset,
		WALLSN:         r.WALLSN,
		Page: PageInfo{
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
		out.Page.Slotted = &SlottedHeader{
			CellCount:      r.Page.Slotted.CellCount,
			ContentStart:   r.Page.Slotted.ContentStart,
			FragFree:       r.Page.Slotted.FragFree,
			PrevLeaf:       uint32(r.Page.Slotted.PrevLeaf),
			NextLeaf:       uint32(r.Page.Slotted.NextLeaf),
			RightmostChild: uint32(r.Page.Slotted.RightmostChild),
		}
	}
	if r.Page.Chain != nil {
		out.Page.Chain = &ChainHeader{
			NextPageID: uint32(r.Page.Chain.NextPageID),
			ChunkBytes: r.Page.Chain.ChunkBytes,
			ChainSeq:   r.Page.Chain.ChainSeq,
		}
	}
	if r.Page.FreeList != nil {
		out.Page.FreeList = &FreeListHeader{
			NextTrunk:  uint32(r.Page.FreeList.NextTrunk),
			EntryCount: r.Page.FreeList.EntryCount,
		}
	}
	return out
}

func convertFreelistReport(f pager.FreelistInspectReport) FreelistReport {
	out := FreelistReport{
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
		out.Trunks = make([]FreeListTrunk, len(f.Trunks))
		for i, t := range f.Trunks {
			out.Trunks[i] = FreeListTrunk{
				PageID:     uint32(t.PageID),
				NextTrunk:  uint32(t.NextTrunk),
				EntryCount: t.EntryCount,
				Source:     t.Source,
			}
		}
	}
	return out
}
