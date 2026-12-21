//go:build !windows

package config

import "syscall"

// diskTotalBytes returns the total capacity of the filesystem holding
// path, via statfs(2). Unlike internal/storage.FreeDiskBytes (which reports
// available free space via stat.Bavail), this needs TOTAL capacity —
// stat.Blocks — since storage.max_size resolves a percentage of disk SIZE,
// not of free space.
func diskTotalBytes(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return uint64(stat.Blocks) * uint64(stat.Bsize), nil
}
