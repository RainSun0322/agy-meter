package setup

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// quote avoids quotation marks where it can: agy passes the line through cmd.exe,
// whose quoting rules differ between callers. Folders such as "C:\Users\Jane Doe" have
// a short 8.3 name without spaces. The other parts of the path stay as they are.
func quote(p string) string {
	const special = " &()^%!'"
	parts := strings.Split(p, `\`)
	for i, part := range parts {
		if !strings.ContainsAny(part, special) {
			continue
		}
		short := shortName(strings.Join(parts[:i+1], `\`))
		if short == "" || strings.ContainsAny(short, special) {
			return `"` + p + `"`
		}
		parts[i] = short
	}
	return strings.Join(parts, `\`)
}

// shortName returns the 8.3 name of the last element of an existing path, or "".
func shortName(p string) string {
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return ""
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) > len(buf) {
		return ""
	}
	return filepath.Base(windows.UTF16ToString(buf[:n]))
}

// Shell runs a command line the way agy does. The line may contain quotation marks. Go
// would escape them in a way that cmd.exe does not understand, so it is passed on as is;
// with /s, cmd.exe removes only the outer pair.
func Shell(ctx context.Context, line string) *exec.Cmd {
	c := exec.CommandContext(ctx, "cmd")
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CmdLine: `cmd /s /c "` + line + `"`}
	return c
}

// launch starts a process that outlives the terminal and agy. An SSH server, for example,
// puts its children into a job that ends with the session. Leave the job where it allows that.
func launch(c *exec.Cmd) error {
	line := ""
	if c.SysProcAttr != nil {
		line = c.SysProcAttr.CmdLine
	}
	var err error
	for _, extra := range []uint32{windows.CREATE_BREAKAWAY_FROM_JOB, 0} {
		try := &exec.Cmd{Path: c.Path, Args: c.Args, Dir: c.Dir, Err: c.Err, SysProcAttr: &syscall.SysProcAttr{HideWindow: true,
			CmdLine: line, CreationFlags: windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP | extra}}
		if err = try.Start(); err == nil {
			return try.Process.Release()
		}
	}
	return err
}

func installService(context.Context) (string, error) {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return "", err
	}
	defer k.Close()
	return "", k.SetStringValue("agy-meter", `"`+background()+`" run`)
}

// startService has nothing to call on Windows; the caller starts the program itself.
func startService(context.Context) error { return errors.New("no service manager") }

func stopService(context.Context) {}

func removeService(context.Context) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.DeleteValue("agy-meter"); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

// removeHome leaves the deletion to a helper, because this very program is inside.
func removeHome(dir string) error {
	c := Shell(context.Background(), `ping -n 3 127.0.0.1 >nul & rmdir /s /q "`+dir+`"`)
	c.Dir = filepath.Dir(dir)
	return launch(c)
}
