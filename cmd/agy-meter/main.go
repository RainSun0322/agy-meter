// Command agy-meter reports Antigravity token usage and quota to your own server.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"agy-meter/internal/api"
	"agy-meter/internal/client"
	"agy-meter/internal/setup"
)

const usage = `用法：agy-meter <命令>

  setup --server <地址> --token <部署码> [--name <设备名>]   注册并安装
  status                 查看运行状态
  scan [--json]          显示将会上报的内容，不发送
  doctor                 检查能否识别账号和额度，排查问题时使用
  agy [--use <方式>]     本机的 agy 太旧时，选择处理方式：update、private 或 later
  update                 更新到服务端提供的版本
  uninstall              卸载并还原所有改动
  version                显示版本

以下命令由系统和 agy 调用：run、ensure、hook、statusline`

func main() {
	if len(os.Args) < 2 {
		fmt.Println(usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := dispatch(ctx, os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		stop()
		os.Exit(1)
	}
}

func dispatch(ctx context.Context, cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	switch cmd {
	case "setup":
		server := fs.String("server", "", "服务端地址")
		code := fs.String("token", "", "部署码")
		name := fs.String("name", "", "设备名，默认使用主机名")
		allowHTTP := fs.Bool("allow-http", false, "允许用明文 HTTP 连接公网地址，只用于临时测试")
		agy := fs.String("agy", os.Getenv("AGY_METER_AGY"), "本机的 agy 太旧时的处理方式：update、private 或 later，默认会询问")
		fs.Parse(args)
		return setup.Setup(ctx, *server, *code, *name, *allowHTTP, *agy, os.Stdout)
	case "run":
		wait := fs.Bool("wait", false, "等待已在运行的实例退出")
		fs.Parse(args)
		return client.Run(ctx, *wait)
	case "ensure":
		return ensure(ctx)
	case "hook":
		// agy waits for hooks and ignores their failures; answer first, then act.
		fmt.Println("{}")
		event := ""
		if len(args) > 0 {
			event = args[0]
		}
		client.Kick(event, os.Stdin)
		ensure(ctx)
		return nil
	case "statusline":
		statusline(ctx)
		return nil
	case "status":
		return status()
	case "doctor":
		return client.Doctor(ctx, os.Stdout)
	case "agy":
		use := fs.String("use", "", "update：更新本机的 agy；private：单独下载一份用于查询；later：暂不处理")
		fs.Parse(args)
		return setup.Agy(ctx, *use, false, os.Stdout)
	case "scan":
		asJSON := fs.Bool("json", false, "输出完整的上报内容")
		fs.Bool("dry-run", true, "总是只显示")
		fs.Parse(args)
		return scan(ctx, *asJSON)
	case "update":
		return setup.Update(ctx, os.Stdout)
	case "uninstall":
		if err := setup.Uninstall(ctx, os.Stdout); err != nil {
			return err
		}
		fmt.Println("已卸载，插件、状态栏、自启和本地数据均已还原。服务端上的历史统计不受影响。")
		return nil
	case "version", "--version", "-v":
		fmt.Printf("agy-meter %s %s/%s\n", api.Version, runtime.GOOS, runtime.GOARCH)
		return nil
	case "help", "--help", "-h":
		fmt.Println(usage)
		return nil
	}
	return fmt.Errorf("未知命令 %q\n\n%s", cmd, usage)
}

// ensure starts the background process if needed. It gives up early, because agy may be
// waiting for it.
func ensure(ctx context.Context) error {
	if _, err := client.LoadConfig(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return setup.Start(ctx)
}

// statusline must stay quiet and succeed: agy drops a status line that keeps failing.
func statusline(ctx context.Context) {
	const nested = "AGY_METER_STATUSLINE"
	if os.Getenv(nested) != "" {
		return // the user's own line must never lead back here
	}
	payload, _ := io.ReadAll(io.LimitReader(os.Stdin, 4<<20))
	done := make(chan struct{})
	cfg, err := client.LoadConfig()
	if err == nil && cfg.StatusLine != "" { // the user's own status line goes on as before
		go func() {
			defer close(done)
			ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
			defer cancel()
			c := setup.Shell(ctx, cfg.StatusLine)
			c.Env = append(os.Environ(), nested+"=1")
			c.Stdin, c.Stdout = strings.NewReader(string(payload)), os.Stdout
			c.Run()
		}()
	} else {
		close(done)
	}
	client.TakeStatusLine(payload)
	ensure(ctx)
	<-done
}

func status() error {
	cfg, err := client.LoadConfig()
	if err != nil {
		return err
	}
	at := func(t int64) string {
		if t == 0 {
			return "还没有"
		}
		return time.Unix(t, 0).Format("2006-01-02 15:04:05")
	}
	running := "未运行，将在下次打开 agy 时启动"
	if client.Running() {
		running = "运行中"
	}
	s := client.ReadState()
	var accounts []string
	for _, a := range s.Accounts {
		switch {
		case a.Email != "":
		case a.Note != "":
			a.Email = "识别不出，" + a.Note
		case a.APIKey:
			a.Email = "使用 Gemini API key，没有账号"
		default:
			a.Email = "未登录" + a.Out
		}
		accounts = append(accounts, a.Name+"："+a.Email)
	}
	if len(accounts) == 0 {
		accounts = []string{"还没有发现会话"}
	}
	every := ""
	if s.Pace.Every > 0 {
		every = fmt.Sprintf("，每 %d 分钟上报一次", s.Pace.Every/60)
	}
	fmt.Printf("版本      %s\n设备      %s（归属 %s）\n服务端    %s\n后台程序  %s\n当前账号  %s\n上次联系  %s\n待上报    %d 条%s\n",
		api.Version, cfg.Device, cfg.Owner, cfg.Server, running, strings.Join(accounts, "\n          "), at(s.LastSync), s.Pending, every)
	if s.Error != "" {
		fmt.Printf("最近错误  %s（%s）\n", s.Error, at(s.LastTry))
	}
	if s.Problem != "" {
		fmt.Printf("需要注意  %s\n", strings.ReplaceAll(s.Problem, "\n", "\n          "))
	}
	return nil
}

func scan(ctx context.Context, asJSON bool) error {
	rep, err := client.Preview(ctx)
	if err != nil {
		return err
	}
	if asJSON {
		e := json.NewEncoder(os.Stdout)
		e.SetIndent("", "  ")
		return e.Encode(rep)
	}
	type sum struct{ calls, in, cr, cw, out int64 }
	by, total := map[string]*sum{}, sum{}
	var order []string
	for _, c := range rep.Usage {
		n := c.Label
		if n == "" {
			n = c.Model
		}
		if by[n] == nil {
			by[n] = &sum{}
			order = append(order, n)
		}
		for _, s := range []*sum{by[n], &total} {
			s.calls++
			s.in += c.Input
			s.cr += c.CacheRead
			s.cw += c.CacheWrite
			s.out += c.Output
		}
	}
	if len(order) == 0 {
		return errors.New("没有找到用量记录")
	}
	fmt.Printf("%-32s %8s %14s %14s %12s %12s\n", "model", "calls", "input", "cache read", "cache write", "output")
	for _, n := range append(order, "total") {
		s := by[n]
		if s == nil {
			s = &total
		}
		fmt.Printf("%-32s %8d %14d %14d %12d %12d\n", n, s.calls, s.in, s.cr, s.cw, s.out)
	}
	for _, a := range rep.Accounts {
		fmt.Println("当前账号：", a.Email)
	}
	fmt.Println("以上内容没有发送。加 --json 可查看完整的上报内容。")
	return nil
}
