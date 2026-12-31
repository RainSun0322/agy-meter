//go:build offline

// Command agy-meter-offline writes the Antigravity token usage of this device into a file. It sends
// nothing anywhere, installs nothing and does not stay.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"time"

	"agy-meter/internal/api"
	"agy-meter/internal/client"
)

const usage = `agy-meter 离线版 %s

把本机一段时间内的 agy 用量写成一个文件，交给管理员在面板里导入。不上传、不安装任何东西。
默认导出上一个 7d 额度周期。写文件之前会列出时间和用量，等待确认。

用法：agy-meter-offline [参数]

  --from <日期>   开始日期，例如 2026-12-01，也可以带时间："2026-12-01 09:00"
  --to <日期>     结束日期，包含这一天；不填就到现在为止
  --days <天数>   最近几天，包含今天
  --out <位置>    写到哪个文件或目录，默认是当前目录
  --name <名称>   设备名，默认使用主机名
  --yes           不再询问，直接导出
  --version       显示版本
`

func main() {
	defer pause()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		pause()
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agy-meter-offline", flag.ExitOnError)
	fs.Usage = func() { fmt.Fprintf(fs.Output(), usage, api.Version) }
	from, to, days := fs.String("from", "", ""), fs.String("to", "", ""), fs.Int("days", 0, "")
	version := fs.Bool("version", false, "")
	e := &client.Export{In: os.Stdin, Say: os.Stdout}
	fs.StringVar(&e.Out, "out", "", "")
	fs.StringVar(&e.Device, "name", "", "")
	fs.BoolVar(&e.Yes, "yes", false, "")
	fs.Parse(args)
	if *version {
		fmt.Printf("agy-meter-offline %s %s/%s\n", api.Version, runtime.GOOS, runtime.GOARCH)
		return nil
	}
	now, err := time.Now(), error(nil)
	switch {
	case fs.NArg() > 0:
		return fmt.Errorf("无法识别的参数 %q，加 --help 查看用法", fs.Arg(0))
	case *days < 0 || *days > 0 && (*from != "" || *to != ""):
		return errors.New("--days 需要大于 0，而且不能和 --from、--to 一起使用")
	case *days > 0:
		y, m, d := now.Date()
		e.From, e.To = time.Date(y, m, d-*days+1, 0, 0, 0, 0, time.Local), now
	case *from != "":
		if e.From, e.To, err = client.Dates(*from+" "+*to, now); err != nil {
			return err
		}
	case *to != "":
		return errors.New("--to 需要和 --from 一起使用")
	}
	fmt.Printf("agy-meter 离线版 %s\n", api.Version)
	return e.Run(ctx)
}
