//go:build !unix

package vfs

func syncDirOS(string) error {
	return nil
}
