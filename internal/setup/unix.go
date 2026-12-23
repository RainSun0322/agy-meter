//go:build !windows

package setup

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

func quote(p string) string {
	if strings.ContainsAny(p, " \t'\"\\$`&|;<>()*?[]#~=%!{}") {
		return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
	return p
}

// Shell runs a command line the way agy does.
func Shell(ctx context.Context, line string) *exec.Cmd {
	return exec.CommandContext(ctx, "sh", "-c", line)
}

// launch starts a process that outlives the terminal and agy. Its descriptors must
// not be inherited, or agy would wait for the hook to finish.
func launch(c *exec.Cmd) error {
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	return c.Process.Release()
}

func removeHome(dir string) error { return os.RemoveAll(dir) }
