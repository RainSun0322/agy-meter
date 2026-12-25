// Package setup puts the client in place: program, agy plugin, status line and
// autostart. Everything is per user and is undone by Uninstall.
package setup

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/api"
	"agy-meter/internal/client"
)

func home() string { h, _ := os.UserHomeDir(); return h }

func exe(name string) string {
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(client.Home(), "bin", name)
}

// Bin is where the program lives once installed.
func Bin() string { return exe("agy-meter") }

// background is the program to use where no console window may appear.
func background() string {
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(exe("agy-meterw")); err == nil {
			return exe("agy-meterw")
		}
	}
	return Bin()
}

// command returns the line that agy passes to sh or cmd.exe.
func command(args string) string { return quote(Bin()) + " " + args }

func pluginDir() string {
	return filepath.Join(home(), ".gemini", "config", "plugins", "agy-meter")
}

func writePlugin() error {
	hook := func(event string) []any {
		return []any{map[string]any{"type": "command", "command": command("hook " + event), "timeout": 10}}
	}
	for name, v := range map[string]any{
		"plugin.json": map[string]any{"$schema": "https://antigravity.google/schemas/v1/plugin.json", "name": "agy-meter", "displayName": "agy-meter",
			"version": "1.0.0", "description": "把 token 用量和剩余额度上报到你自己的服务端。不读取对话内容和凭据。"},
		"hooks.json": map[string]any{"agy-meter": map[string]any{"SessionStart": hook("SessionStart"), "Stop": hook("Stop")}},
		filepath.Join("sidecars", "agent", "sidecar.json"): map[string]any{"display_name": "agy-meter", "description": "随 Antigravity App 启动用量统计。",
			"command": background(), "args": []string{"ensure"}, "restart_policy": "never"},
	} {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		p := filepath.Join(pluginDir(), name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// copySelf installs the running program unless it already runs from its final place.
func copySelf() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if p, err := filepath.EvalSymlinks(self); err == nil {
		self = p
	}
	dst := Bin()
	if p, err := filepath.EvalSymlinks(dst); err == nil && p == self {
		return nil
	}
	files := map[string]string{self: dst}
	if runtime.GOOS == "windows" { // the build without a console window comes along
		files[filepath.Join(filepath.Dir(self), "agy-meterw.exe")] = exe("agy-meterw")
	}
	for src, dst := range files {
		b, err := os.ReadFile(src)
		if errors.Is(err, os.ErrNotExist) && src != self {
			continue // background falls back to the ordinary build
		}
		if err != nil {
			return err
		}
		if err := replace(dst, b); err != nil {
			return err
		}
	}
	return nil
}

// replace swaps a program file. Windows cannot overwrite a running one, but can rename it.
func replace(dst string, b []byte) error {
	if runtime.GOOS == "windows" {
		os.Remove(dst + ".old")
		os.Rename(dst, dst+".old")
	}
	return client.WriteFile(dst, b, 0o755)
}

// Install sets everything up for an enrolled device and starts the background process.
func Install(ctx context.Context, out io.Writer) error {
	cfg, err := client.LoadConfig()
	if err != nil {
		return err
	}
	stop(ctx) // an older version may be running
	if err := copySelf(); err != nil {
		return err
	}
	if err := writePlugin(); err != nil {
		return fmt.Errorf("安装 agy 插件失败：%w", err)
	}
	if err := setStatusLine(cfg); err != nil {
		fmt.Fprintln(out, "提示：没有设置状态栏，打开 agy 后要等第一条消息才会触发自启。", err)
	}
	note, err := installService(ctx)
	if err != nil {
		fmt.Fprintln(out, "提示：没有设置开机自启，将随 agy 启动。", err)
	} else if note != "" {
		fmt.Fprintln(out, note)
	}
	return Start(ctx)
}

// Start brings the background process up if it is not running.
func Start(ctx context.Context) error {
	if client.Running() {
		return nil
	}
	os.Remove(client.StopFile())
	if startService(ctx) == nil {
		return nil
	}
	return launch(exec.Command(background(), "run"))
}

// stop ends the background process, whoever started it.
func stop(ctx context.Context) {
	stopService(ctx)
	if !client.Running() {
		return
	}
	client.WriteFile(client.StopFile(), nil, 0o600)
	for i := 0; i < 40 && client.Running(); i++ {
		time.Sleep(250 * time.Millisecond)
	}
	os.Remove(client.StopFile())
}

// Uninstall removes everything Install did, and the local data.
func Uninstall(ctx context.Context, out io.Writer) error {
	var errs []error
	if err := restoreStatusLine(); err != nil {
		errs = append(errs, err)
	}
	if err := os.RemoveAll(pluginDir()); err != nil {
		errs = append(errs, err)
	}
	stop(ctx)
	if err := client.Leave(ctx); err != nil && !errors.Is(err, client.ErrNotEnrolled) {
		fmt.Fprintln(out, "提示：没能通知服务端，面板中会一直显示这台设备，可以在那里停用它。", err)
	}
	if err := removeService(ctx); err != nil {
		errs = append(errs, err)
	}
	if err := removeHome(client.Home()); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// Setup enrolls the device if needed, installs, and waits for the first report. agy is what
// to do if every agy on the machine is too old, or "" to ask.
func Setup(ctx context.Context, server, code, name string, allowHTTP bool, agy string, out io.Writer) error {
	given := server
	server, err := client.CheckServer(ctx, given, false)
	if err != nil && allowHTTP {
		if server, err = client.CheckServer(ctx, given, true); err == nil {
			fmt.Fprintln(out, "注意：正在用明文 HTTP 连接公网，令牌和统计数据可能被途经的网络看到，只适合临时测试。")
		}
	}
	if err != nil {
		return err
	}
	cfg, err := client.LoadConfig()
	if err != nil && !errors.Is(err, client.ErrNotEnrolled) {
		return err
	}
	if cfg != nil && cfg.Server == server && client.Ping(ctx, cfg) == nil {
		fmt.Fprintf(out, "本设备已注册为「%s」，归属 %s，只更新程序。要换到别的账号名下，请先卸载再安装。\n", cfg.Device, cfg.Owner)
	} else {
		if code == "" {
			return errors.New("缺少部署码")
		}
		if name == "" {
			name, _ = os.Hostname()
		}
		next, err := client.Enroll(ctx, server, code, name, cfg)
		if err != nil {
			return fmt.Errorf("注册失败：%w", err)
		}
		if cfg != nil {
			next.Agy, next.Roots, next.T3Home, next.AgyChoice, next.StatusLine = cfg.Agy, cfg.Roots, cfg.T3Home, cfg.AgyChoice, cfg.StatusLine
			if !bytes.Equal(next.Salt, cfg.Salt) { // another server or owner
				stop(ctx)
				if err := client.ForgetHistory(); err != nil {
					return err
				}
			}
		}
		if err := next.Save(); err != nil {
			return err
		}
		cfg = next
		fmt.Fprintf(out, "已注册为「%s」，归属 %s。\n", cfg.Device, cfg.Owner)
	}
	// The background process will see neither this variable nor the PATH of the terminal.
	t3, agyPath := cmp.Or(os.Getenv("T3CODE_HOME"), cfg.T3Home), cmp.Or(agycli.OnlyOnPath(ctx), cfg.Agy)
	if t3 != cfg.T3Home || agyPath != cfg.Agy {
		cfg.T3Home, cfg.Agy = t3, agyPath
		if err := cfg.Save(); err != nil {
			return err
		}
	}
	began := time.Now().Unix()
	if err := Install(ctx, out); err != nil {
		return err
	}
	for i := 0; ; i++ {
		if s := client.ReadState(); s.LastTry >= began {
			if s.Error != "" {
				return fmt.Errorf("程序已安装，但首次上报失败，会自动重试：%s", s.Error)
			}
			fmt.Fprintln(out, "首次上报成功，后台程序运行中。")
			break
		}
		if i == 40 {
			fmt.Fprintln(out, "已安装。历史记录较多，后台正在读取，读完会一次性上报。")
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err := Agy(ctx, agy, agy == "" && cfg.AgyChoice != client.AgyLater, out); err != nil {
		fmt.Fprintln(out, "提示：", err)
	}
	fmt.Fprintf(out, `
会上报：每次模型调用的时间、模型、token 数和所在的应用，账号的剩余额度，脱敏后的邮箱，设备名和系统。
不上报：对话、提示词、代码、文件路径、项目信息、完整邮箱、登录凭据。
查看将上报的内容：%[1]s scan --json
查看状态：%[1]s status
卸载：%[1]s uninstall
`, quote(Bin()))
	return nil
}

// Update installs the build the server offers, if it differs from the current one.
func Update(ctx context.Context, out io.Writer) error {
	cfg, err := client.LoadConfig()
	if err != nil {
		return err
	}
	m, err := client.FetchManifest(ctx, cfg)
	if err != nil {
		return err
	}
	target := runtime.GOOS + "-" + runtime.GOARCH
	files := map[string]string{target: Bin()}
	if runtime.GOOS == "windows" {
		files[target+"-w"] = exe("agy-meterw")
	}
	changed := false
	for t, path := range files {
		f, ok := m.Files[t]
		if !ok {
			return fmt.Errorf("服务端没有 %s 的客户端", t)
		}
		if cur, err := os.ReadFile(path); err == nil && hash(cur) == f.SHA256 {
			continue
		}
		b, err := client.Download(ctx, cfg, t, f)
		if err != nil {
			return err
		}
		if err := replace(path, b); err != nil {
			return err
		}
		changed = true
	}
	if !changed {
		fmt.Fprintf(out, "已是服务端提供的版本 %s。\n", api.Version)
		return nil
	}
	stop(ctx)
	if err := Start(ctx); err != nil {
		return err
	}
	fmt.Fprintf(out, "已更新到 %s 并重新启动。\n", m.Version)
	return Agy(ctx, "", true, out)
}

func run(ctx context.Context, name string, args ...string) error {
	b, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(b)); msg != "" {
			return fmt.Errorf("%s: %s", name, msg)
		}
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}
