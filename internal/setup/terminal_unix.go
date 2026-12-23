//go:build !windows

package setup

import "os"

// terminal returns the terminal of the user, or nil without one.
func terminal() *os.File {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	return f
}
