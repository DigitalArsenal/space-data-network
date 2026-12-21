//go:build !windows

package remotepages

import (
	"os"
	"syscall"
)

// allocated is the bytes a file takes on disk (holes excluded).
func allocated(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	if s, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int64(s.Blocks) * 512
	}
	return fi.Size()
}

// freeBytes is the space free to the node on path's filesystem.
func freeBytes(path string) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
