//go:build !windows

package client

import "golang.org/x/sys/unix"

// freeDiskMB returns -1 when it cannot tell.
func freeDiskMB(dir string) int {
	var st unix.Statfs_t
	if unix.Statfs(dir, &st) != nil {
		return -1
	}
	return int(st.Bavail * uint64(st.Bsize) >> 20)
}
