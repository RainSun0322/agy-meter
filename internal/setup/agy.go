package setup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"agy-meter/internal/agycli"
	"agy-meter/internal/client"
)

// choices are the answers to the question what to do about an agy that is too old.
var choices = map[string]string{"1": client.AgyUpdate, "2": client.AgyPrivate, "3": client.AgyLater, "": client.AgyLater}

// Agy makes sure that some agy on this machine can say who is signed in and how much quota is
// left. If none can, choice says what to do about it, or the user is asked. With quiet, an
// earlier decision to leave everything as it is still counts.
func Agy(ctx context.Context, choice string, quiet bool, out io.Writer) error {
	cfg, err := client.LoadConfig()
	if err != nil {
		return err
	}
	if choice != "" && choice != client.AgyUpdate && choice != client.AgyPrivate && choice != client.AgyLater {
		return fmt.Errorf("无法识别的选项 %q，可以是 update、private 或 later", choice)
	}
	old := client.OldAgy(ctx, cfg)
	if len(old) == 0 {
		switch {
		case !client.AnyAgy(cfg):
			fmt.Fprintln(out, "还没有找到 agy。装好之后客户端会自己发现，不需要重启。")
		case !quiet:
			fmt.Fprintln(out, "本机的 agy 可以正常查询，不需要处理。")
		}
		return nil
	}
	if choice == "" && quiet {
		if choice = cfg.AgyChoice; choice == client.AgyLater {
			fmt.Fprintf(out, "本机的 agy 仍然太旧，查不到登录的账号。想改变处理方式，请运行 %s agy。\n", quote(Bin()))
			return nil
		}
	}
	fmt.Fprintln(out, "\n本机的 agy 太旧，查不到登录的账号和剩余额度：")
	for _, o := range old {
		fmt.Fprintf(out, "  %s：%s\n", o.Name, o.Note)
	}
	if choice == "" {
		if choice = ask(out); choice == "" {
			fmt.Fprintf(out, "这里无法提问，所以没有做任何改动。要处理的话，请运行 %s agy。\n", quote(Bin()))
			return nil
		}
	}
	if choice != cfg.AgyChoice {
		cfg.AgyChoice = choice
		if err := cfg.Save(); err != nil {
			return err
		}
	}
	shown := -1
	progress := func(share float64) {
		if p := int(share * 10); p != shown {
			shown = p
			fmt.Fprintf(out, "  已下载 %d%%\n", p*10)
		}
	}
	switch choice {
	case client.AgyLater:
		fmt.Fprintf(out, "好的，暂不处理。更新 agy 之后会自动识别，也可以重新运行安装命令。\n  命令行：agy update\n  T3 Code：在它的 Antigravity 设置里更新\n  以后想换一种处理方式：%s agy\n", quote(Bin()))
		restart(ctx) // the background process may still act on the earlier choice
		return nil
	case client.AgyUpdate:
		path := agycli.Installed(ctx, cfg.Agy)
		if path != "" {
			fmt.Fprintf(out, "正在更新 %s\n", path)
		} else {
			fmt.Fprintf(out, "正在安装 agy 命令行到 %s\n", agycli.Place())
		}
		err = agycli.Upgrade(ctx, path, out, progress)
	case client.AgyPrivate:
		fmt.Fprintln(out, "正在从 Google 官方地址下载，只用于查询：")
		_, err = client.FetchAgy(ctx, progress)
	}
	if err != nil {
		restart(ctx)
		return fmt.Errorf("获取新版 agy 失败：%w。后台会自动重试", err)
	}
	restart(ctx)
	if old = client.OldAgy(ctx, cfg); len(old) > 0 {
		return errors.New("更新后仍然无法查询：" + old[0].Note)
	}
	fmt.Fprintf(out, "完成。账号和额度稍后会出现在面板上，也可以用 %s status 查看。\n", quote(Bin()))
	return nil
}

var openTerminal = terminal

func restart(ctx context.Context) {
	stop(ctx)
	Start(ctx)
}

// ask lets the user choose. It returns "" when nobody is there to answer: the installer often
// runs from a pipe, so the question goes to the terminal instead of the standard input.
func ask(out io.Writer) string {
	in := openTerminal()
	if in == nil {
		return ""
	}
	defer in.Close()
	fmt.Fprint(out, `
请选择处理方式：
  1  更新本机的 agy 命令行，没有就安装一份。以后太旧时会自动更新
  2  单独下载一份，只用于查询，约 350 MB。不再需要时自动删除
  3  暂不处理，自己更新后再运行安装命令
`)
	sc := bufio.NewScanner(in)
	for range 5 {
		fmt.Fprint(out, "请输入 1、2 或 3（直接回车为 3）：")
		read := make(chan bool, 1)
		go func() { read <- sc.Scan() }() // only now: a console that is being read may not be written to
		select {
		case ok := <-read:
			if c := choices[strings.TrimSpace(sc.Text())]; c != "" || !ok {
				return c
			}
		case <-time.After(5 * time.Minute):
			fmt.Fprintln(out)
			return client.AgyLater
		}
	}
	return client.AgyLater
}
