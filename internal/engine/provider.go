package engine

import (
	"fmt"
	"sync"

	"github.com/dgathogo/zenithdb/internal/catalog"
	"github.com/dgathogo/zenithdb/internal/informationschema"
	"github.com/dgathogo/zenithdb/internal/table"
)

// sharedTableProvider integrates catalog.Catalog and mutable tables in memory.
type sharedTableProvider struct {
	mu     sync.RWMutex
	cat    *catalog.Catalog
	info   *informationschema.Scanner
	tables map[string]*table.Table
}

func newSharedTableProvider(cat *catalog.Catalog) *sharedTableProvider {
	return &sharedTableProvider{
		cat:    cat,
		info:   informationschema.NewScanner(cat),
		tables: make(map[string]*table.Table),
	}
}

func (p *sharedTableProvider) GetTable(name string) (table.View, error) {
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
	if tbl, err := p.info.GetTable(name); err == nil {
		return tbl, nil
	}

	return nil, fmt.Errorf("%w: %s", ErrTableNotFound, name)
}

// GetPhysical returns the concrete table for the sanctioned DDL escape hatch
// (structure mutation on committed state) and physical machinery — never for
// row access.
func (p *sharedTableProvider) GetPhysical(name string) (*table.Table, error) {
	p.mu.RLock()
	userTbl, ok := p.tables[name]
	p.mu.RUnlock()
	if ok {
		return userTbl, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrTableNotFound, name)
}

func (p *sharedTableProvider) addTable(name string, tbl *table.Table) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tables[name] = tbl
}
