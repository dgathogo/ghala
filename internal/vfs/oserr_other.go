//go:build !windows

package vfs

func isOSNotDirError(error) bool {
	return false
}
