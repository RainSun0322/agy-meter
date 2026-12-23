package client

import "golang.org/x/sys/windows"

// freeDiskMB returns -1 when it cannot tell.
func freeDiskMB(dir string) int {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return -1
	}
	var free uint64
	if windows.GetDiskFreeSpaceEx(p, &free, nil, nil) != nil {
		return -1
	}
	return int(free >> 20)
}
