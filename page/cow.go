package page

// CoWManager coordinates Copy-on-Write (CoW) page modifications.
type CoWManager struct {
	pd        *PageDirectory
	reclaimer *EpochReclaimer
}

// NewCoWManager creates a CoWManager bound to a PageDirectory and EpochReclaimer.
func NewCoWManager(pd *PageDirectory, reclaimer *EpochReclaimer) *CoWManager {
	return &CoWManager{
		pd:        pd,
		reclaimer: reclaimer,
	}
}

// BeginCoW loads the current PageBuffer for id, allocates a fresh 8KB PageBuffer
// from the reclaimer pool, and copies the existing bytes into the new buffer.
// If the page was not previously stored, an empty initialized buffer is returned.
func (m *CoWManager) BeginCoW(id ID) (oldBuf, newBuf *PageBuffer, err error) {
	oldBuf = m.pd.Load(id)
	newBuf = m.reclaimer.Allocate()
	if oldBuf != nil {
		copy(newBuf.Data[:], oldBuf.Data[:])
	}
	return oldBuf, newBuf, nil
}

// CommitCoW atomically swaps the new page buffer into the PageDirectory using CAS,
// retires the old buffer into the EpochReclaimer, and advances the global epoch.
// Returns true if the swap succeeded, or false if the old buffer was changed by another writer.
func (m *CoWManager) CommitCoW(id ID, oldBuf, newBuf *PageBuffer) bool {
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
