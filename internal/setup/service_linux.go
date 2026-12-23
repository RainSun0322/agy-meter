package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const unitName = "agy-meter.service"

func root() bool { return os.Getuid() == 0 }

func unitPath() string {
	if d := os.Getenv("AGY_METER_UNIT_DIR"); d != "" {
		return filepath.Join(d, unitName)
	}
	if root() {
		return "/etc/systemd/system/" + unitName
	}
	d := os.Getenv("XDG_CONFIG_HOME")
	if d == "" {
		d = filepath.Join(home(), ".config")
	}
	return filepath.Join(d, "systemd", "user", unitName)
}

func systemctl(ctx context.Context, args ...string) error {
	if !root() {
		if os.Getenv("XDG_RUNTIME_DIR") == "" { // unset after su, although the manager runs
			os.Setenv("XDG_RUNTIME_DIR", fmt.Sprintf("/run/user/%d", os.Getuid()))
		}
		args = append([]string{"--user"}, args...)
	}
	return run(ctx, "systemctl", args...)
}

func installService(ctx context.Context) (string, error) {
	extra, target := "", "default.target"
	if root() {
		extra, target = "Environment=HOME="+home()+"\n", "multi-user.target"
	}
	if d := os.Getenv("AGY_METER_HOME"); d != "" {
		extra += "Environment=AGY_METER_HOME=" + d + "\n"
	}
	unit := `[Unit]
Description=Antigravity usage meter
After=network-online.target
StartLimitIntervalSec=0

[Service]
ExecStart="` + strings.ReplaceAll(Bin(), "%", "%%") + `" run --wait
` + extra + `Restart=always
RestartSec=10
Nice=10

[Install]
WantedBy=` + target + "\n"
	p := unitPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(unit), 0o644); err != nil {
		return "", err
	}
	err := systemctl(ctx, "daemon-reload")
	if err == nil {
		err = systemctl(ctx, "enable", unitName)
	}
	if err != nil {
		os.Remove(p)
		return "", err
	}
	if root() {
		return "", nil
	}
	// Without lingering, the user's services end with the last SSH session.
	if out, _ := exec.CommandContext(ctx, "loginctl", "show-user", fmt.Sprint(os.Getuid()), "-p", "Linger").Output(); strings.TrimSpace(string(out)) == "Linger=yes" {
		return "", nil
	}
	if err := run(ctx, "loginctl", "enable-linger"); err != nil {
		return "提示：退出登录后后台程序会停止，下次登录或打开 agy 时恢复。如需常驻，请执行 sudo loginctl enable-linger " + os.Getenv("USER"), nil
	}
	return "已为当前用户开启 linger，退出登录后仍会运行。卸载时会保留该设置，可用 loginctl disable-linger 关闭。", nil
}

func startService(ctx context.Context) error {
	if _, err := os.Stat(unitPath()); err != nil {
		return err
	}
	return systemctl(ctx, "restart", unitName)
}

func stopService(ctx context.Context) {
	if _, err := os.Stat(unitPath()); err == nil {
		systemctl(ctx, "stop", unitName)
	}
}

func removeService(ctx context.Context) error {
	p := unitPath()
	if _, err := os.Stat(p); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	systemctl(ctx, "disable", unitName)
	if err := os.Remove(p); err != nil {
		return err
	}
	return systemctl(ctx, "daemon-reload")
}
