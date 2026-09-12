package page

// ValidateRowSize enforces the 8100-byte hard row boundary for a single record payload.
//
// Any record exceeding MaxRowSize (8100 bytes) returns ErrRowTooLarge. Overflow chain pages
// are excluded from the MVP, so a single oversized payload is rejected outright rather than
// split across pages.
func ValidateRowSize(size int) error {
	if size < 0 || size > MaxRowSize {
		return ErrRowTooLarge
	}
	return nil
}
