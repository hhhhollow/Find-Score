package main

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const label = "com.hhhhollow.gradeMonitor"

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func plist(exe, dir string, minutes int) []byte {
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>ProgramArguments</key><array><string>%s</string><string>check</string></array>
<key>WorkingDirectory</key><string>%s</string>
<key>EnvironmentVariables</key><dict><key>FIND_SCORE_HOME</key><string>%[3]s</string></dict>
<key>RunAtLoad</key><true/>
<key>StartInterval</key><integer>%[4]d</integer>
<key>ProcessType</key><string>Background</string>
<key>ExitTimeOut</key><integer>30</integer>
<key>Umask</key><integer>63</integer>
<key>StandardOutPath</key><string>/dev/null</string>
<key>StandardErrorPath</key><string>%[3]s/launchd.stderr.log</string>
</dict></plist>
`, label, xmlEscape(exe), xmlEscape(dir), minutes*60)
}

var unloaded = errors.New("后台任务未加载")

func launch(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %w %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func launchPrint(ctx context.Context, target string) ([]byte, bool) {
	info, err := exec.CommandContext(ctx, "/bin/launchctl", "print", target).Output()
	return info, err == nil
}

func launchSummary(info []byte) []string {
	var lines []string
	depth := 0
	for _, raw := range strings.Split(string(info), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "}") {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth == 1 && (strings.HasPrefix(line, "state =") || strings.HasPrefix(line, "runs =") || strings.HasPrefix(line, "last exit code =")) {
			lines = append(lines, line)
		}
		if strings.HasSuffix(line, "{") {
			depth++
		}
	}
	return lines
}

func (a *app) serviceStatus(path string, def []byte, c config, configErr error, info []byte, loaded bool) error {
	fmt.Fprintln(a.stdout, "定义文件:", path)
	for _, line := range launchSummary(info) {
		fmt.Fprintln(a.stdout, line)
	}
	valid := false
	if configErr != nil {
		fmt.Fprintf(a.stdout, "配置状态: 无效 (%v)\n", configErr)
		if _, readErr := os.Stat(path); os.IsNotExist(readErr) {
			fmt.Fprintln(a.stdout, "后台任务定义缺失，修复配置后请执行 find-score start")
		}
	} else {
		current, readErr := os.ReadFile(path)
		valid = readErr == nil && bytes.Equal(current, def)
		if valid {
			fmt.Fprintln(a.stdout, "后台程序:", a.exe)
		} else {
			fmt.Fprintln(a.stdout, "后台任务定义缺失或已过期，请执行 find-score restart")
		}
	}
	interval := c.Interval
	if configErr != nil || interval <= 0 {
		interval = defaultInterval
	}
	ok, err := a.printHealth(interval)
	if err != nil {
		return err
	}
	fmt.Fprintln(a.stdout, "=== 最近日志 ===")
	if err = a.logs(15); err != nil {
		return err
	}
	if !loaded {
		return unloaded
	}
	if configErr != nil {
		return configErr
	}
	if !ok || !valid {
		return errors.New("请检查后台任务或查询状态")
	}
	return nil
}

func (a *app) service(ctx context.Context, action string) error {
	if runtime.GOOS != "darwin" {
		return errors.New("后台服务仅支持 macOS")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	path := filepath.Join(home, "Library", "LaunchAgents", label+".plist")
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	target := domain + "/" + label
	c, configErr := a.loadConfig()
	if configErr != nil && action != "stop" && action != "status" {
		return configErr
	}
	def := plist(a.exe, a.dir, c.Interval)
	if action == "render" {
		_, err = a.stdout.Write(def)
		return err
	}
	info, loaded := launchPrint(ctx, target)
	if action == "status" {
		return a.serviceStatus(path, def, c, configErr, info, loaded)
	}
	if action == "stop" {
		if loaded {
			if err = launch(ctx, "bootout", target); err != nil {
				return err
			}
		}
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Fprintln(a.stdout, "后台任务已停止")
		return nil
	}
	if loaded {
		if err = launch(ctx, "bootout", target); err != nil {
			return err
		}
		// launchctl bootout can finish tearing down asynchronously; wait briefly before re-bootstrapping.
		for range 10 {
			if _, still := launchPrint(ctx, target); !still {
				break
			}
			if err = sleepCtx(ctx, 200*time.Millisecond); err != nil {
				return err
			}
		}
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err = atomicWrite(path, def); err != nil {
		return err
	}
	if err = launch(ctx, "enable", target); err != nil {
		return err
	}
	var bootErr error
	for i := range 3 {
		if i > 0 {
			if err = sleepCtx(ctx, time.Duration(i)*300*time.Millisecond); err != nil {
				return err
			}
		}
		if bootErr = launch(ctx, "bootstrap", domain, path); bootErr == nil {
			break
		}
	}
	if bootErr != nil {
		return bootErr
	}
	fmt.Fprintln(a.stdout, "后台任务已加载:", path)
	return nil
}
