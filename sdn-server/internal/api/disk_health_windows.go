//go:build windows

package api

import "golang.org/x/sys/windows"

func diskSpaceStat(path string) (freeBytes, totalBytes uint64, err error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	if err := windows.GetDiskFreeSpaceEx(name, &freeBytes, &totalBytes, nil); err != nil {
		return 0, 0, err
	}
	return freeBytes, totalBytes, nil
}
