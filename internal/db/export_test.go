package db

import "ghala.dev/internal/pager"

// PagerForTest exposes the underlying *pager.Pager strictly for package db_test tests.
func (e *Engine) PagerForTest() *pager.Pager {
	if e == nil {
		return nil
	}
	return e.pager
}
