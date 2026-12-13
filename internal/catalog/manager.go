package catalog

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"ghala.dev/internal/btree"
	"ghala.dev/internal/page"
	"ghala.dev/internal/pager"
	"ghala.dev/internal/prql"
)

// Manager owns the atomic latest *Catalog snapshot and coordinates MVCC schema reads/writes.
type Manager struct {
	latest atomic.Pointer[Catalog]
}

// Load reads the initial catalog state from r and returns a new Manager.
func Load(ctx context.Context, r pager.PageReader) (*Manager, error) {
	cat, err := LoadCatalogFromReader(ctx, r)
	if err != nil {
		return nil, err
	}
	m := &Manager{}
	m.latest.Store(cat)
	return m, nil
}

// Latest returns the current committed *Catalog snapshot via a wait-free atomic load.
func (m *Manager) Latest() *Catalog {
	if m == nil {
		return nil
	}
	return m.latest.Load()
}

// Replace atomically publishes a newly rebuilt *Catalog snapshot (e.g., after online VACUUM).
func (m *Manager) Replace(cat *Catalog) {
	if m == nil || cat == nil {
		return
	}
	m.latest.Store(cat)
}

// CatalogForReadTx returns the immutable *Catalog matching r's snapshot epoch and root.
// When concurrent DDL has advanced Latest() past r's snapshot, it reloads from r's MVCC
// snapshot without mutating Latest().
func (m *Manager) CatalogForReadTx(ctx context.Context, r pager.PageReader) (*Catalog, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if m == nil || r == nil {
		return nil, ErrInvalidArgument
	}
	sb := r.Superblock()
	if cur := m.latest.Load(); cur != nil &&
		cur.Epoch() == sb.SchemaEpoch &&
		cur.SchemaRootPageID() == sb.SchemaRootPageID {
		return cur, nil
	}
	return LoadCatalogFromReader(ctx, r)
}

// PersistCatalog persists cat to sys_schema on rw, updates Page 0 schema metadata, and
// registers an OnCommit hook to publish the committed snapshot to m.
func (m *Manager) PersistCatalog(ctx context.Context, rw pager.PageReadWriter, cat *Catalog) (*Catalog, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if m == nil || rw == nil || cat == nil {
		return nil, ErrInvalidArgument
	}
	committed, err := writeCatalogToSysSchema(ctx, rw, cat)
	if err != nil {
		return nil, err
	}
	rw.OnCommit(func() {
		m.latest.Store(committed)
	})
	return committed, nil
}

// PersistSequenceWatermark updates tableName's persisted sequence watermark in sys_schema.
// It reads rw's live sys_schema B+Tree directly so multiple calls inside one WriteTx never
// collide on key allocation, and leaves Manager.Latest() untouched to preserve epoch-scoped
// MVCC snapshot isolation for active ReadTxs.
func (m *Manager) PersistSequenceWatermark(
	ctx context.Context,
	rw pager.PageReadWriter,
	tableName string,
	seqVal int64,
) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if m == nil || rw == nil || tableName == "" || seqVal < 0 {
		return ErrInvalidArgument
	}
	sb := rw.Superblock()
	if sb.SchemaRootPageID == page.SuperblockPageID {
		return ErrNotFound
	}
	if uint32(sb.SchemaRootPageID) >= rw.TotalPages() {
		return ErrCorruptCatalog
	}

	scanned, err := scanSysSchema(ctx, rw, sb.SchemaRootPageID)
	if err != nil {
		return err
	}

	var tblRow *sysTableRow
	for i := range scanned.tables {
		if strings.EqualFold(scanned.tables[i].name, tableName) {
			tblRow = &scanned.tables[i]
			break
		}
	}
	if tblRow == nil {
		return ErrNotFound
	}

	lowerName := strings.ToLower(tblRow.name)
	var seqCol string
	var seqKey int64
	for _, s := range scanned.seqs {
		if strings.EqualFold(s.tableName, tblRow.name) {
			seqCol = s.sequenceCol
			break
		}
	}
	if k, ok := scanned.sysKeys[sysObjKey{kind: KindSequence, name: lowerName}]; ok {
		seqKey = k
	} else {
		seqKey = scanned.maxSysKey + 1
		if cur := m.latest.Load(); cur != nil &&
			cur.Epoch() == sb.SchemaEpoch &&
			cur.SchemaRootPageID() == sb.SchemaRootPageID {
			if tbl, ok := cur.Table(tblRow.name); ok {
				seqCol = tbl.SequenceCol
			}
		} else {
			stmts, err := prql.Compile(tblRow.canonicalDDL, nil)
			if err == nil && len(stmts) == 1 {
				if ct, ok := stmts[0].(*prql.CreateTableStmt); ok {
					for _, c := range ct.Columns {
						if c.AutoIncrement {
							seqCol = c.Name
							break
						}
					}
				}
			}
		}
	}

	payload := encodeSysRow(sysRow{
		kind: KindSequence,
		seq: sysSequenceRow{
			tableName:   tblRow.name,
			sequenceCol: seqCol,
			sequenceVal: seqVal,
		},
	})
	return (btree.Table{Root: sb.SchemaRootPageID}).Put(ctx, rw, seqKey, payload)
}

// ReadSequenceWatermark reads table's persisted sequence watermark from r's MVCC snapshot.
// If the table exists without a KindSequence row yet, it returns (0, true, nil).
func ReadSequenceWatermark(ctx context.Context, r pager.PageReader, table string) (int64, bool, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
	}
	if r == nil || table == "" {
		return 0, false, ErrInvalidArgument
	}
	sb := r.Superblock()
	if sb.SchemaRootPageID == page.SuperblockPageID {
		return 0, false, nil
	}
	if uint32(sb.SchemaRootPageID) >= r.TotalPages() {
		return 0, false, ErrCorruptCatalog
	}

	sysTbl := btree.Table{Root: sb.SchemaRootPageID}
	cur, err := sysTbl.OpenCursor(ctx, r)
	if err != nil {
		return 0, false, wrapCatalogErr(ctx, err)
	}
	defer func() { _ = cur.Close() }()

	ok, err := cur.First(ctx)
	if err != nil {
		return 0, false, wrapCatalogErr(ctx, err)
	}

	var (
		tableFound bool
		hasSeq     bool
		seqVal     int64
	)
	for ok {
		val, err := cur.Value(ctx)
		if err != nil {
			return 0, false, wrapCatalogErr(ctx, err)
		}
		row, err := decodeSysRow(val)
		if err != nil {
			return 0, false, err
		}
		switch row.kind {
		case KindTable:
			if strings.EqualFold(row.tbl.name, table) {
				tableFound = true
			}
		case KindSequence:
			if strings.EqualFold(row.seq.tableName, table) {
				seqVal = row.seq.sequenceVal
				hasSeq = true
			}
		}
		ok, err = cur.Next(ctx)
		if err != nil {
			return 0, false, wrapCatalogErr(ctx, err)
		}
	}
	if err := cur.Close(); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, false, err
		}
		return 0, false, fmt.Errorf("%w: %w", ErrCorruptCatalog, err)
	}
	if !tableFound {
		return 0, false, nil
	}
	if !hasSeq {
		return 0, true, nil
	}
	return seqVal, true, nil
}
