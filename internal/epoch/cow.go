package epoch

import "github.com/dgathogo/zenithdb/internal/page"

// CoWManager coordinates Copy-on-Write (CoW) page modifications.
type CoWManager struct {
	pd        *Directory
	reclaimer *Reclaimer
}

// NewCoWManager creates a CoWManager bound to a Directory and Reclaimer.
func NewCoWManager(pd *Directory, reclaimer *Reclaimer) *CoWManager {
	return &CoWManager{
		pd:        pd,
		reclaimer: reclaimer,
	}
}

// BeginCoW loads the current Buffer for id, allocates a fresh page-sized Buffer
// from the reclaimer pool, and copies the existing bytes into the new buffer.
// If the page was not previously stored, an empty initialized buffer is returned.
func (m *CoWManager) BeginCoW(id page.ID) (oldBuf, newBuf *page.Buffer, err error) {
	oldBuf = m.pd.Load(id)
	newBuf = m.reclaimer.Allocate()
	if oldBuf != nil {
		copy(newBuf[:], oldBuf[:])
	}
	return oldBuf, newBuf, nil
}

// CommitCoW atomically swaps the new page buffer into the Directory using CAS,
// retires the old buffer into the Reclaimer, and advances the global epoch.
// Returns true if the swap succeeded, or false if the old buffer was changed by another writer.
func (m *CoWManager) CommitCoW(id page.ID, oldBuf, newBuf *page.Buffer) bool {
	if !m.pd.CompareAndSwap(id, oldBuf, newBuf) {
		m.reclaimer.Retire(newBuf)
		return false
	}
	if oldBuf != nil {
		m.reclaimer.Retire(oldBuf)
	}
	m.reclaimer.Advance()
	return true
}
