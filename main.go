package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

var version = "3.0.0"

const help = `Find-Score · BISTU 成绩监控
  find-score [check [--manual] [--notify-always]]   查询成绩，默认执行 check
  find-score start|restart|stop|status|render      管理 macOS 定时任务
  find-score config                               检查配置与健康状态
  find-score logs [-n N | --lines N]              查看最近 N 行，0 表示全部
  find-score cookie [-i | --import | --clear]     查看、导入或清理 Cookie
  find-score test-notify                          测试 Bark 通知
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

func showConfig(c config) error {
	b := c.Bark
	fmt.Printf("配置状态: 有效\n学号: %s\n查询间隔: %d 分钟\n告警冷却: %g 小时\n告警阈值: 连续失败 %d 次\n", mask(c.JWXT.Username), c.Interval, c.Cooldown, c.Threshold)
	u, _ := url.Parse(b.Server)
	fmt.Printf("Bark: https://%s | %s | %s\n", u.Host, b.Group, b.Sound)
	if c.Heartbeat != "" {
		h, _ := url.Parse(c.Heartbeat)
		fmt.Println("外部心跳: https://" + h.Host)
	}
	_, err := printHealth(c.Interval)
	return err
}

func logs(n int) error {
	data, err := os.ReadFile(logFile)
	if os.IsNotExist(err) {
		fmt.Println("暂无日志")
		return nil
	}
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if n > 0 && len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	fmt.Println(strings.Join(lines, "\n"))
	return nil
}

var usage = errors.New("参数错误，请查看 find-score --help。Cookie 仅支持通过 cookie -i 输入")

func run(args []string) error {
	action := "check"
	if len(args) > 0 {
		action = args[0]
		args = args[1:]
	}
	fs := flag.NewFlagSet("find-score", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var manual, always, importing, clear bool
	var n int
	switch action {
	case "-h", "--help", "help":
		fmt.Println(help)
		return nil
	case "--version":
		fmt.Println("find-score", version)
		return nil
	case "check":
		fs.BoolVar(&manual, "manual", false, "输出摘要并等待查询锁")
		fs.BoolVar(&always, "notify-always", false, "无变化时也发送回执")
	case "cookie":
		fs.BoolVar(&importing, "i", false, "从标准输入导入")
		fs.BoolVar(&importing, "import", false, "从标准输入导入")
		fs.BoolVar(&clear, "clear", false, "删除本地 Cookie")
	case "logs":
		fs.IntVar(&n, "lines", 30, "日志行数")
		fs.IntVar(&n, "n", 30, "日志行数")
	case "config", "test-notify", "start", "restart", "stop", "status", "render":
	default:
		return usage
	}
	if err := fs.Parse(args); err == flag.ErrHelp {
		fmt.Println(help)
		fs.SetOutput(os.Stdout)
		fs.PrintDefaults()
		return nil
	} else if err != nil || fs.NArg() != 0 || importing && clear || n < 0 {
		return usage
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	dir, err := runtimeDir(exe)
	if err != nil {
		return err
	}
	if err = os.Chdir(dir); err != nil {
		return err
	}
	switch action {
	case "start", "restart", "stop", "status", "render":
		return service(action, exe, dir)
	case "logs":
		return logs(n)
	case "cookie":
		return manageCookie(importing, clear)
	case "config":
		fmt.Println("配置文件:", filepath.Join(dir, configFile))
	}
	c, err := loadConfig()
	if err != nil {
		return err
	}
	switch action {
	case "config":
		return showConfig(c)
	case "test-notify":
		if !c.send("Find-Score 测试通知", "这是一条来自 Find-Score 的测试通知，通道工作正常！🎉") {
			return errors.New("Bark 测试通知发送失败")
		}
		fmt.Println("Bark 测试通知发送成功")
		return nil
	default:
		return check(c, manual, always)
	}
}

func main() {
	syscall.Umask(0077)
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "❌", err)
		if errors.Is(err, usage) {
			os.Exit(2)
		}
		if errors.Is(err, unloaded) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}
