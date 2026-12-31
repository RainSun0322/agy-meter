//go:build offline

package main

import (
	"bufio"
	"fmt"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// pause keeps the window open that Explorer has made for this program, until somebody has read what
// it says. In a terminal there are other programs besides this one.
func pause() {
	var ids [2]uint32
	n, _, _ := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	if n == 1 {
		fmt.Print("\n按回车键关闭窗口。")
		bufio.NewReader(os.Stdin).ReadString('\n')
	}
}
