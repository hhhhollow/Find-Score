package main

import (
	"bytes"
	"errors"
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const label = "com.hhhhollow.gradeMonitor"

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
`, label, html.EscapeString(exe), html.EscapeString(dir), minutes*60)
}

var unloaded = errors.New("后台任务未加载")

func launch(args ...string) error {
	out, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("launchctl %s: %w %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return nil
}

func service(action, exe, dir string) error {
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
	c, configErr := loadConfig()
	if configErr != nil && action != "stop" && action != "status" {
		return configErr
	}
	def := plist(exe, dir, c.Interval)
	if action == "render" {
		_, err = os.Stdout.Write(def)
		return err
	}
	info, err := exec.Command("/bin/launchctl", "print", target).Output()
	loaded := err == nil
	if action == "status" {
		fmt.Println("定义文件:", path)
		for _, line := range strings.Split(string(info), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "state =") || strings.HasPrefix(line, "runs =") || strings.HasPrefix(line, "last exit code =") {
				fmt.Println(line)
			}
		}
		current, err := os.ReadFile(path)
		valid := err == nil && bytes.Equal(current, def) && configErr == nil
		if valid {
			fmt.Println("后台程序:", exe)
		} else {
			fmt.Println("后台任务定义缺失或已过期，请执行 find-score restart")
		}
		ok, err := printHealth(max(c.Interval, 1))
		if err != nil {
			return err
		}
		fmt.Println("=== 最近日志 ===")
		if err = logs(15); err != nil {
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
	if action == "stop" {
		if loaded {
			if err = launch("bootout", target); err != nil {
				return err
			}
		}
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Println("后台任务已停止")
		return nil
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err = atomicWrite(path, def); err != nil {
		return err
	}
	if loaded {
		if err = launch("bootout", target); err != nil {
			return err
		}
	}
	if err = launch("enable", target); err != nil {
		return err
	}
	if err = launch("bootstrap", domain, path); err != nil {
		return err
	}
	fmt.Println("后台任务已加载:", path)
	return nil
}
