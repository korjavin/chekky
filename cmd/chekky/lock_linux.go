//go:build linux

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Keep the inode in place on release: unlinking would let a new process lock a
// different file while a competitor still held the original inode.
func processLock(dataDir string) (*os.File, error) {
	info, err := os.Stat(dataDir)
	if err != nil || !info.IsDir() {
		return nil, fmt.Errorf("configured data directory unavailable")
	}
	f, err := os.OpenFile(filepath.Join(dataDir, "chekky.lock"), os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, fmt.Errorf("open process lock failed")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("acquire process lock failed; another process may be running")
	}
	return f, nil
}
