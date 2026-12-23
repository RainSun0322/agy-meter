//go:build !windows

package agycli

import "os/exec"

func hide(*exec.Cmd) {}
