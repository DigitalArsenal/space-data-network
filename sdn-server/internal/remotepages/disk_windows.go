//go:build windows

package remotepages

import "os"

func allocated(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func freeBytes(string) int64 { return -1 }
