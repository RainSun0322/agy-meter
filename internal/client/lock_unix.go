//go:build !windows

package client

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// lock takes the single-instance lock. With wait it blocks until the lock is free.
func lock(wait bool) (release func(), ok bool, err error) {
	if err := os.MkdirAll(Home(), 0o700); err != nil {
		return nil, false, err
	}
	f, err := os.OpenFile(file("lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	how := unix.LOCK_EX
	if !wait {
		how |= unix.LOCK_NB
	}
	for {
		err = unix.Flock(int(f.Fd()), how)
		if err != unix.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return func() { f.Close() }, true, nil
}

func freeMemoryMB() int { return memAvailable() }
