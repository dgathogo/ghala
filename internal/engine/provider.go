package engine

import (
	"fmt"
	"sync"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/exec"
)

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
	// Fast path: user tables registered in mutable memory (the dominant OLTP
	// pattern). Checking the cache first avoids the catalog lookup entirely,
	// which allocates a schema string per column on every call.
	p.mu.RLock()
	userTbl, ok := p.tables[name]
	p.mu.RUnlock()
	if ok {
		return userTbl, nil
	}

	// Slow path: information_schema views and catalog-only tables.
	tbl, err := p.info.GetTable(name)
	if err == nil {
		return tbl, nil
	}

	return nil, fmt.Errorf("table not found: %s", name)
}

func (p *sharedTableProvider) addTableWithMeta(name string, cols []string, meta []exec.ColumnMeta) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tables[name] = exec.NewTableDataWithMeta(cols, meta)
}
