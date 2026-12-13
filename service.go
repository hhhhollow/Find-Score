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
	if err := ctx.Err(); err != nil {
		return err
	}
	out, err := exec.CommandContext(ctx, "/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("launchctl %s: %w %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func launchPrint(ctx context.Context, target string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	cmd := exec.CommandContext(ctx, "/bin/launchctl", "print", target)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	info, err := cmd.Output()
	if err == nil {
		return info, true, nil
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && (exitErr.ExitCode() == 113 || exitErr.ExitCode() == 3) {
		return nil, false, nil
	}
	msg := strings.TrimSpace(stderr.String())
	if msg == "" {
		return nil, false, fmt.Errorf("launchctl print: %w", err)
	}
	return nil, false, fmt.Errorf("launchctl print: %w %s", err, msg)
}

func launchTopLevel(info []byte) ([]string, string) {
	var lines []string
	var program string
	depth := 0
	for _, raw := range strings.Split(string(info), "\n") {
		raw = strings.TrimRight(raw, "\r")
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
		if depth == 1 {
			if strings.HasPrefix(line, "state =") || strings.HasPrefix(line, "runs =") || strings.HasPrefix(line, "last exit code =") {
				lines = append(lines, line)
			} else if idx := strings.Index(raw, "program ="); idx >= 0 && strings.TrimSpace(raw[:idx]) == "" {
				program = strings.TrimPrefix(raw[idx+len("program ="):], " ")
			}
		}
		if strings.HasSuffix(line, "{") {
			depth++
		}
	}
	return lines, program
}

func launchSummary(info []byte) []string {
	lines, _ := launchTopLevel(info)
	return lines
}

func (a *app) serviceStatus(path string, def []byte, c config, configErr error, info []byte, loaded bool) error {
	fmt.Fprintln(a.stdout, "定义文件:", path)
	summaryLines, loadedProgram := launchTopLevel(info)
	for _, line := range summaryLines {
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
		fileValid := readErr == nil && bytes.Equal(current, def)
		programMatch := !loaded || loadedProgram == "" || loadedProgram == a.exe
		valid = fileValid && programMatch
		switch {
		case valid:
			fmt.Fprintln(a.stdout, "后台程序:", a.exe)
		case fileValid && !programMatch:
			fmt.Fprintln(a.stdout, "已加载程序:", loadedProgram)
			fmt.Fprintln(a.stdout, "定义文件程序:", a.exe)
			fmt.Fprintln(a.stdout, "已加载后台程序与当前版本不一致，请执行 find-score restart")
		default:
			fmt.Fprintln(a.stdout, "后台任务定义缺失或已过期，请执行 find-score restart")
		}
	}
	interval := c.Interval
	if configErr != nil || interval <= 0 {
		interval = defaultInterval
	}
	ok, healthErr := a.printHealthFor(interval, c.JWXT.Username)
	fmt.Fprintln(a.stdout, "=== 最近日志 ===")
	logErr := a.logs(15)
	if logErr != nil {
		fmt.Fprintf(a.stdout, "读取日志失败: %v\n", logErr)
	}
	if !loaded {
		return unloaded
	}
	if configErr != nil {
		return configErr
	}
	if healthErr != nil {
		return healthErr
	}
	if !ok || !valid {
		return errors.New("请检查后台任务或查询状态")
	}
	if logErr != nil {
		return logErr
	}
	return nil
}

func bootstrapWithRetry(ctx context.Context, domain, target, path string) error {
	if err := launch(ctx, "enable", target); err != nil {
		return err
	}
	var bootErr error
	for i := range 3 {
		if i > 0 {
			if err := sleepCtx(ctx, time.Duration(i)*300*time.Millisecond); err != nil {
				return err
			}
		}
		if bootErr = launch(ctx, "bootstrap", domain, path); bootErr == nil {
			return nil
		}
	}
	return bootErr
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
	interval := c.Interval
	if configErr != nil || interval <= 0 {
		interval = defaultInterval
	}
	def := plist(a.exe, a.dir, interval)
	if action == "render" {
		_, err = a.stdout.Write(def)
		return err
	}
	info, loaded, printErr := launchPrint(ctx, target)
	if printErr != nil {
		return printErr
	}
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
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	oldDef, oldReadErr := os.ReadFile(path)
	hadOld := oldReadErr == nil
	if oldReadErr != nil && !os.IsNotExist(oldReadErr) {
		return oldReadErr
	}
	wasLoaded := loaded
	restore := func(cause error) error {
		restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if hadOld {
			if writeErr := atomicWrite(path, oldDef); writeErr != nil {
				return fmt.Errorf("%w（恢复旧定义文件失败: %v）", cause, writeErr)
			}
			if wasLoaded {
				if bootErr := bootstrapWithRetry(restoreCtx, domain, target, path); bootErr != nil {
					return fmt.Errorf("%w（已恢复旧定义文件，但重新加载旧任务失败: %v）", cause, bootErr)
				}
				return fmt.Errorf("%w（已恢复原后台任务）", cause)
			}
			return fmt.Errorf("%w（已恢复旧定义文件）", cause)
		}
		_ = os.Remove(path)
		return cause
	}
	if wasLoaded {
		if err = launch(ctx, "bootout", target); err != nil {
			return err
		}
		// launchctl bootout can finish tearing down asynchronously; wait briefly before re-bootstrapping.
		for range 10 {
			_, still, checkErr := launchPrint(ctx, target)
			if checkErr != nil {
				if errors.Is(checkErr, context.Canceled) {
					return restore(checkErr)
				}
				break
			}
			if !still {
				break
			}
			if err = sleepCtx(ctx, 200*time.Millisecond); err != nil {
				return restore(err)
			}
		}
	}
	if err = atomicWrite(path, def); err != nil {
		return restore(err)
	}
	if err = bootstrapWithRetry(ctx, domain, target, path); err != nil {
		return restore(err)
	}
	fmt.Fprintln(a.stdout, "后台任务已加载:", path)
	return nil
}
