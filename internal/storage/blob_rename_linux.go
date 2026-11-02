package storage

import "golang.org/x/sys/unix"

// Fail closed when the filesystem does not support atomic no-replace rename.
func renameExclusive(old, new string) error {
	return unix.Renameat2(unix.AT_FDCWD, old, unix.AT_FDCWD, new, unix.RENAME_NOREPLACE)
}
