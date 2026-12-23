package setup

import (
	"os"

	"golang.org/x/sys/windows"
)

// terminal returns the console of the user, or nil without one.
func terminal() *os.File {
	f, err := os.OpenFile("CONIN$", os.O_RDWR, 0)
	if err != nil {
		return nil
	}
	var mode uint32
	if windows.GetConsoleMode(windows.Handle(f.Fd()), &mode) != nil {
		f.Close()
		return nil
	}
	return f
}
