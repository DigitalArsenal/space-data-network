//go:build !windows

package api

import "syscall"

func diskSpaceStat(path string) (freeBytes, totalBytes uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, 0, err
	}
	bsize := uint64(stat.Bsize)
	return uint64(stat.Bavail) * bsize, uint64(stat.Blocks) * bsize, nil
}
