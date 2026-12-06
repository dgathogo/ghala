//go:build !darwin

package vfs

import "os"

func syncOSCache(f *os.File) error {
	return f.Sync()
}

func syncFullMedia(f *os.File) error {
	return f.Sync()
}
