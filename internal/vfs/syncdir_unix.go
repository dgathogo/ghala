//go:build unix

package vfs

import "os"

func syncDirOS(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return mapOSError(err)
	}
	serr := f.Sync()
	cerr := f.Close()
	if serr != nil {
		return mapOSError(serr)
	}
	if cerr != nil {
		return mapOSError(cerr)
	}
	return nil
}
