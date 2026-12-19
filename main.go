package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

var version = "3.0.0"

const help = `Find-Score · BISTU 成绩监控
  find-score [check [--manual] [--notify-always]] 查询成绩，默认执行 check
  find-score check --list                         手动查询并按学期列出全部成绩
  find-score start|restart|stop|status|render      管理 macOS 定时任务
  find-score config                               检查配置与健康状态
  find-score logs [-n N | --lines N]              查看最近 N 行，0 表示全部
  find-score cookie [-i | --import | --clear]     查看、导入或清理 Cookie
  find-score preview                              用示例数据在本地预览通知
  find-score test-notify                          发送 Bark 测试通知
  find-score --version                            查看版本`

func mask(s string) string {
	r := []rune(s)
	n := len(r)
	if n <= 4 {
		return strings.Repeat("*", n)
	}
	prefix := min(4, n-3)
	return string(r[:prefix]) + strings.Repeat("*", n-prefix-2) + string(r[n-2:])
}

func displayHTTPSHost(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return "https://" + u.Host
	}
	return "https://"
}

func (a *app) showConfig(c config) error {
	b := c.Bark
	fmt.Fprintf(a.stdout, "配置状态: 有效\n学号: %s\n查询间隔: %d 分钟\n告警冷却: %g 小时\n告警阈值: 连续失败 %d 次\n",
		mask(c.JWXT.Username), c.Interval, c.Cooldown, c.Threshold)
	fmt.Fprintf(a.stdout, "Bark: %s | %s | %s\n", displayHTTPSHost(b.Server), b.Group, b.Sound)
	if c.Heartbeat != "" {
		fmt.Fprintln(a.stdout, "外部心跳:", displayHTTPSHost(c.Heartbeat))
	}
	for _, w := range c.Warnings {
		fmt.Fprintln(a.stdout, "⚠️", w)
	}
	_, err := a.printHealthFor(c.Interval, c.JWXT.Username)
	return err
}

func (a *app) logs(n int) error {
	data, err := os.ReadFile(a.path(logFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(bytes.TrimSpace(data)) == 0 {
		fmt.Fprintln(a.stdout, "暂无日志")
		return nil
	}
	data = bytes.TrimRight(data, "\r\n")
	if n > 0 {
		start := len(data)
		for range n {
			start = bytes.LastIndexByte(data[:start], '\n')
			if start < 0 {
				break
			}
		}
		data = data[start+1:]
	}
	fmt.Fprintln(a.stdout, strings.ReplaceAll(string(data), "\r\n", "\n"))
	return nil
}

var usage = errors.New("参数错误，请查看 find-score --help。Cookie 仅支持通过 cookie -i 输入")

func resolveExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		return resolved, nil
	}
	return filepath.Abs(exe)
}

func run(ctx context.Context, args []string) error {
	a := newApp()
	defer a.notifyClient.CloseIdleConnections()
	return a.run(ctx, args)
}

func (a *app) run(ctx context.Context, args []string) error {
	action := "check"
	if len(args) > 0 {
		action, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("find-score", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var check checkOptions
	var importing, clear bool
	var n int
	switch action {
	case "-h", "--help", "help", "--version":
		if len(args) != 0 {
			return usage
		}
		if action == "--version" {
			fmt.Fprintln(a.stdout, "find-score", version)
		} else {
			fmt.Fprintln(a.stdout, help)
		}
		return nil
	case "check":
		fs.BoolVar(&check.manual, "manual", false, "输出摘要并等待查询锁")
		fs.BoolVar(&check.list, "list", false, "手动查询，在本机按学期列出课程、成绩与学期加权平均分")
		fs.BoolVar(&check.always, "notify-always", false, "无变化时也发送回执")
	case "cookie":
		fs.BoolVar(&importing, "i", false, "从标准输入导入")
		fs.BoolVar(&importing, "import", false, "从标准输入导入")
		fs.BoolVar(&clear, "clear", false, "删除本地 Cookie")
	case "logs":
		fs.IntVar(&n, "lines", 30, "日志行数")
		fs.IntVar(&n, "n", 30, "日志行数")
	case "config", "preview", "test-notify", "start", "restart", "stop", "status", "render":
	default:
		return usage
	}
	if err := fs.Parse(args); err == flag.ErrHelp {
		fmt.Fprintln(a.stdout, help)
		fs.SetOutput(a.stdout)
		fs.PrintDefaults()
		return nil
	} else if err != nil || fs.NArg() != 0 || importing && clear || n < 0 {
		return usage
	}

	if action == "preview" {
		return previewNotifications(a.stdout)
	}
	if a.dir == "" {
		var err error
		a.exe, err = resolveExecutable()
		if err != nil {
			return err
		}
		a.dir, err = runtimeDir(a.exe)
		if err != nil {
			return err
		}
	}
	switch action {
	case "start", "restart", "stop", "status", "render":
		return a.service(ctx, action)
	case "logs":
		return a.logs(n)
	case "cookie":
		return a.manageCookie(ctx, importing, clear)
	case "config":
		fmt.Fprintln(a.stdout, "配置文件:", a.path(configFile))
	}
	c, err := loadConfig(a.path(configFile))
	if err != nil {
		return err
	}
	switch action {
	case "config":
		return a.showConfig(c)
	case "test-notify":
		if err := a.send(ctx, c, notification{
			Title: "Find-Score 测试通知",
			Body:  "这是一条来自 Find-Score 的测试通知，通道工作正常！🎉",
		}); err != nil {
			return fmt.Errorf("Bark 测试通知发送失败: %w", err)
		}
		fmt.Fprintln(a.stdout, "Bark 测试通知发送成功")
		return nil
	default:
		return a.check(ctx, c, check)
	}
}

func main() {
	unix.Umask(0077)
	ctx, stop := signal.NotifyContext(context.Background(), unix.SIGTERM, unix.SIGINT)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "❌", err)
		switch {
		case errors.Is(err, usage):
			os.Exit(2)
		case errors.Is(err, unloaded):
			os.Exit(3)
		case errors.Is(err, context.Canceled):
			os.Exit(130)
		default:
			os.Exit(1)
		}
	}
}
