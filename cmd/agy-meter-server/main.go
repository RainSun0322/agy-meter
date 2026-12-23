// Command agy-meter-server collects reports from devices and serves the panel.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	_ "time/tzdata" // minimal systems and containers have no time zone files

	"agy-meter/internal/api"
	"agy-meter/internal/server"
)

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	listen := flag.String("listen", env("AGY_METER_LISTEN", "127.0.0.1:8787"), "监听地址")
	data := flag.String("data", env("AGY_METER_DATA", "data"), "数据目录")
	public := flag.String("public-url", os.Getenv("AGY_METER_PUBLIC_URL"), "对外地址，用于生成部署命令，例如 https://meter.example.com；默认取自浏览器访问时的地址")
	trusted := flag.String("trusted-proxies", env("AGY_METER_TRUSTED_PROXIES", "127.0.0.0/8,::1"), "反向代理的地址，只信任它们传来的 X-Forwarded-* 头")
	allowHTTP := flag.Bool("allow-http", os.Getenv("AGY_METER_ALLOW_HTTP") == "1", "允许设备用明文 HTTP 从公网上报，只用于临时测试")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "agy-meter-server %s\n\n用法：\n  agy-meter-server [参数]                        启动服务\n  agy-meter-server [参数] reset-password <用户名>  生成重设密码的链接\n  agy-meter-server [参数] backup <文件>            备份数据库，运行中也可以执行\n  agy-meter-server version                       显示版本\n\n参数（也可以用环境变量 AGY_METER_LISTEN、AGY_METER_DATA、AGY_METER_PUBLIC_URL、AGY_METER_TRUSTED_PROXIES、AGY_METER_ALLOW_HTTP=1）：\n", api.Version)
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 1 && flag.Arg(0) == "version" { // must not create a data directory
		fmt.Println("agy-meter-server", api.Version)
		return
	}
	if err := run(*listen, *data, *public, *trusted, *allowHTTP, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		os.Exit(1)
	}
}

func run(listen, data, public, trusted string, allowHTTP bool, args []string) error {
	proxies, err := server.ParseTrusted(trusted)
	if err != nil {
		return fmt.Errorf("trusted-proxies：%w", err)
	}
	logger := log.New(os.Stderr, "", log.LstdFlags)
	s, err := server.Open(server.Config{Data: data, Public: public, Trusted: proxies, Log: logger, AllowHTTP: allowHTTP})
	if err != nil {
		return err
	}
	defer s.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	base := strings.TrimRight(public, "/")
	if base == "" {
		host, port, err := net.SplitHostPort(listen)
		if err != nil {
			return fmt.Errorf("listen：%w", err)
		}
		if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
			host = "127.0.0.1"
		}
		base = "http://" + net.JoinHostPort(host, port)
	}
	switch {
	case len(args) == 2 && args[0] == "reset-password":
		token, err := s.ResetLink(ctx, args[1])
		if err != nil {
			return err
		}
		fmt.Printf("请在 72 小时内打开此链接设置新密码：\n%s/#link=%s\n", base, token)
		return nil
	case len(args) == 2 && args[0] == "backup":
		return s.Backup(ctx, args[1])
	case len(args) > 0:
		return fmt.Errorf("未知命令 %q", strings.Join(args, " "))
	}
	l, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	token, err := s.Bootstrap(ctx)
	if err != nil {
		return err
	}
	logger.Printf("agy-meter-server %s 正在监听 %s", api.Version, listen)
	if allowHTTP {
		logger.Print("注意：已允许设备用明文 HTTP 从公网上报，测试结束后请关闭 allow-http")
	}
	if token != "" {
		logger.Printf("还没有管理员。请在 72 小时内打开此链接创建：\n\n    %s/#link=%s\n", base, token)
	}
	return s.Serve(ctx, l)
}
