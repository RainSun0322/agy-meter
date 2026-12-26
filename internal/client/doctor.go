package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/api"
)

// Doctor shows what the client finds on this machine and what agy answers. The output can be
// passed on: it holds no full address and not the name of the user's directory.
func Doctor(ctx context.Context, w io.Writer) error {
	user, _ := os.UserHomeDir()
	short := func(p string) string {
		if rest, ok := strings.CutPrefix(p, user); ok && user != "" {
			return "~" + rest
		}
		return p
	}
	fmt.Fprintf(w, "agy-meter %s %s/%s\n", api.Version, runtime.GOOS, runtime.GOARCH)
	cfg, err := LoadConfig()
	switch {
	case errors.Is(err, ErrNotEnrolled):
		cfg = new(Config)
		fmt.Fprintln(w, "服务端：还没有注册")
	case err != nil:
		return err
	default:
		if err := Ping(ctx, cfg); err != nil {
			fmt.Fprintf(w, "服务端：连接失败，%v\n", err)
		} else {
			fmt.Fprintln(w, "服务端：可以连接")
		}
	}
	fmt.Fprintf(w, "后台程序：%s\n", map[bool]string{true: "运行中", false: "未运行"}[Running()])

	base := cfg.T3Home
	if base == "" {
		base = filepath.Join(user, ".t3")
	}
	homes := findHomes(cfg, file("agy.log"))
	for _, p := range []struct {
		name  string
		paths []string
	}{{"命令行", agycli.All(cfg.Agy)}, {"IDE 自带", []string{agycli.Bundled()}}, {"T3 Code 自带", []string{t3Agy(base)}}, {"客户端自备", []string{spareAgy()}}} {
		if len(p.paths) == 0 || p.paths[0] == "" {
			fmt.Fprintf(w, "agy（%s）：没有\n", p.name)
			continue
		}
		for _, path := range p.paths {
			version, foreign := agycli.CLI{Path: path}.Identify(ctx)
			switch {
			case foreign:
				version = "不是命令行版"
			case version == "":
				version = "没有回答"
			}
			fmt.Fprintf(w, "agy（%s）：%s，%s\n", p.name, version, short(path))
		}
	}
	var q *Queue
	if exists(file("queue.db")) {
		if q, err = OpenQueue(); err != nil {
			return err
		}
		defer q.Close()
	}

	for _, h := range homes {
		count, newest := 0, time.Time{}
		for _, dir := range h.dirs {
			es, _ := os.ReadDir(dir)
			for _, e := range es {
				if i, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), ".db") {
					count++
					if i.ModTime().After(newest) {
						newest = i.ModTime()
					}
				}
			}
		}
		fmt.Fprintf(w, "\n%s  %s\n  会话：%d 个", h.name, short(h.dirs[0]), count)
		if count > 0 {
			fmt.Fprintf(w, "，最近 %s", newest.Format("2006-01-02 15:04"))
		}
		if q != nil {
			if l, err := q.lastLogin(h.id); err == nil && l.ts > 0 {
				who := l.email
				if who == "" {
					who = "没有账号"
				}
				fmt.Fprintf(w, "\n  后台记录：%s 起 %s", time.Unix(l.ts, 0).Format("2006-01-02 15:04"), who)
			}
		}
		began := time.Now()
		took := func() string { return fmt.Sprintf("（%.1f 秒）", time.Since(began).Seconds()) }
		email, err := h.account(ctx, true)
		switch {
		case errors.Is(err, agycli.ErrSignedOut):
			reason := agycli.SignedOut{}
			errors.As(err, &reason)
			fmt.Fprintf(w, "\n  账号：未登录%s%s\n", reason.Reason, took())
			continue
		case err != nil:
			fmt.Fprintf(w, "\n  账号：识别不出，%s%s\n", anonymous(err.Error()), took())
			continue
		}
		fmt.Fprintf(w, "\n  账号：%s%s\n", MaskEmail(email), took())
		began = time.Now()
		rs, err := h.usage(ctx)
		if err != nil {
			fmt.Fprintf(w, "  额度：读取失败，%s%s\n", anonymous(err.Error()), took())
			continue
		}
		fmt.Fprintf(w, "  额度：%d 个窗口%s\n", len(rs), took())
	}

	if b, err := os.ReadFile(file("client.log")); err == nil {
		lines := strings.Split(strings.TrimSpace(anonymous(string(b))), "\n")
		fmt.Fprintf(w, "\n最近的日志\n  %s\n", strings.Join(lines[max(0, len(lines)-8):], "\n  "))
	}
	return nil
}
