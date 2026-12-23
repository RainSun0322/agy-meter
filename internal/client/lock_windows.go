package client

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func lock(wait bool) (release func(), ok bool, err error) {
	if err := os.MkdirAll(Home(), 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(file("lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if !wait {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	err = windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, new(windows.Overlapped))
	if err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) || errors.Is(err, windows.ERROR_IO_PENDING) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() { f.Close() }, true, nil
}

func freeMemoryMB() int { return -1 }
