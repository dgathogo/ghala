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
