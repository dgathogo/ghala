//go:build !darwin

package storage

import "os"

// fsyncData flushes f to durable storage. On platforms where fsync already
// reaches physical media (Linux, Windows) it is identical to os.File.Sync, so
// the two barriers collapse into one.
func fsyncData(f *os.File) error {
	return f.Sync()
}
