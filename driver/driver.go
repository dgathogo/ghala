package driver

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"zenithdb/catalog"
	"zenithdb/exec"
	"zenithdb/page"
	"zenithdb/telemetry"
	"zenithdb/wal"
)

func init() {
	sql.Register("zenithdb", &Driver{})
}

// Driver implements database/sql/driver.Driver.
type Driver struct{}

// Open opens a database connection to the specified DSN.
func (d *Driver) Open(name string) (driver.Conn, error) {
	cfg, err := ParseDSN(name)
	if err != nil {
		return nil, err
	}

	db, err := getOrCreateDatabase(cfg)
	if err != nil {
		return nil, err
	}

	return db.NewConn(), nil
}

var (
	registryMu sync.Mutex
	registry   = make(map[string]*Database)
)

func getOrCreateDatabase(cfg *Config) (*Database, error) {
	registryMu.Lock()
	defer registryMu.Unlock()

	cleanPath := cfg.Path
	if cleanPath != ":memory:" {
		abs, err := filepath.Abs(cleanPath)
		if err == nil {
			cleanPath = abs
		}
	}

	if db, exists := registry[cleanPath]; exists && !db.isClosed() {
		db.connCount.Add(1)
		return db, nil
	}

	cat := catalog.NewCatalog()
	provider := newSharedTableProvider(cat)

	var walWriter *wal.Writer
	var fm *page.FileManager

	if cleanPath != ":memory:" {
		m, err := page.OpenFileManager(cleanPath, os.O_CREATE|os.O_RDWR)
		if err != nil {
			return nil, err
		}
		fm = m

		pageCount, err := fm.PageCount()
		if err != nil {
			_ = fm.Close()
			return nil, err
		}

		if pageCount == 0 {
			// Initialize Page 0
			h0 := page.NewDefaultHeader0()
			buf0 := make([]byte, page.PageSize)
			if err := h0.Encode(buf0); err != nil {
				_ = fm.Close()
				return nil, err
			}
			if err := fm.WritePage(0, buf0); err != nil {
				_ = fm.Close()
				return nil, err
			}
			// Save bootstrap catalog
			if err := cat.Save(fm); err != nil {
				_ = fm.Close()
				return nil, err
			}
		} else {
			// Existing database: load catalog from Pages 2-6
			loadedCat, err := catalog.LoadCatalog(fm)
			if err == nil {
				cat = loadedCat
				provider = newSharedTableProvider(cat)
			}
		}

		walPath := cleanPath + ".wal"
		w, err := wal.OpenWriter(walPath)
		if err == nil {
			walWriter = w
			// Replay WAL on startup if companion file exists
			walData, err := os.ReadFile(walPath)
			if err == nil && len(walData) > 0 {
				_, _ = catalog.ReplayCatalogWAL(walData, fm)
				loadedCat, err := catalog.LoadCatalog(fm)
				if err == nil {
					cat = loadedCat
					provider = newSharedTableProvider(cat)
				}
			}
		}

		// Restore existing user tables into provider
		for _, tbl := range cat.Tables() {
			if !cat.IsSystemTable(tbl.TableID) {
				tblCopy := tbl
				tblName := cat.TableName(&tblCopy)
				cols, _ := cat.GetColumnsByTableID(tbl.TableID)
				colNames := make([]string, len(cols))
				colMetas := make([]exec.ColumnMeta, len(cols))
				for i, col := range cols {
					colCopy := col
					colNames[i] = cat.ColumnName(&colCopy)
					colMetas[i] = exec.ColumnMeta{
						Name:       colNames[i],
						IsNullable: col.IsNullable,
						IsPrimary:  !col.IsNullable,
					}
				}
				provider.addTableWithMeta(tblName, colNames, colMetas)
			}
		}
	}

	db := &Database{
		path:      cleanPath,
		cat:       cat,
		provider:  provider,
		walWriter: walWriter,
		fm:        fm,
		nextTxID:  atomic.Uint32{},
	}
	db.nextTxID.Store(1)
	db.connCount.Store(1)

	registry[cleanPath] = db
	return db, nil
}

// Database represents shared database state across connections.
type Database struct {
	mu        sync.RWMutex
	path      string
	cat       *catalog.Catalog
	provider  *sharedTableProvider
	walWriter *wal.Writer
	fm        *page.FileManager
	closed    bool
	connCount atomic.Int64
	nextTxID  atomic.Uint32
}

func (db *Database) isClosed() bool {
	db.mu.RLock()
	defer db.mu.RUnlock()
	return db.closed
}

func (db *Database) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()

	if db.closed {
		return nil
	}
	db.closed = true

	if db.walWriter != nil {
		_ = db.walWriter.Close()
	}
	if db.fm != nil {
		_ = db.fm.Close()
	}

	registryMu.Lock()
	delete(registry, db.path)
	registryMu.Unlock()

	return nil
}

func (db *Database) NewConn() *Conn {
	return &Conn{
		db: db,
	}
}

// sharedTableProvider integrates catalog.Catalog and mutable TableData in-memory.
type sharedTableProvider struct {
	mu     sync.RWMutex
	cat    *catalog.Catalog
	info   *exec.CatalogTableProvider
	tables map[string]*exec.TableData
}

func newSharedTableProvider(cat *catalog.Catalog) *sharedTableProvider {
	return &sharedTableProvider{
		cat:    cat,
		info:   exec.NewCatalogTableProvider(cat),
		tables: make(map[string]*exec.TableData),
	}
}

func (p *sharedTableProvider) GetTable(name string) (*exec.TableData, error) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	tbl, err := p.info.GetTable(name)
	if err == nil {
		// If table exists in mutable memory, return it with rows
		if userTbl, ok := p.tables[name]; ok {
			return userTbl, nil
		}
		return tbl, nil
	}

	if userTbl, ok := p.tables[name]; ok {
		return userTbl, nil
	}

	return nil, fmt.Errorf("table not found: %s", name)
}

func (p *sharedTableProvider) addTableWithMeta(name string, cols []string, meta []exec.ColumnMeta) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tables[name] = exec.NewTableDataWithMeta(cols, meta)
}

// Result implements driver.Result.
type Result struct {
	lastInsertID int64
	rowsAffected int64
}

func (r *Result) LastInsertId() (int64, error) {
	return r.lastInsertID, nil
}

func (r *Result) RowsAffected() (int64, error) {
	return r.rowsAffected, nil
}

// Snapshot returns a point-in-time snapshot of engine metrics.
func (db *Database) Snapshot() telemetry.Snapshot {
	return telemetry.Default.Snapshot()
}

// ResetTelemetry zeroes all metrics counters and gauges.
func (db *Database) ResetTelemetry() {
	telemetry.Default.Reset()
}

// RemoveDatabaseForTest closes and cleans up a database instance.
func RemoveDatabaseForTest(path string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if db, ok := registry[path]; ok {
		_ = db.Close()
	}
	_ = os.Remove(path)
	_ = os.Remove(path + ".wal")
}
