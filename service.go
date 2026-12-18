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
	stderrPath := filepath.Join(dir, "launchd.stderr.log")
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>ProgramArguments</key><array><string>%s</string><string>check</string></array>
<key>WorkingDirectory</key><string>%s</string>
<key>EnvironmentVariables</key><dict><key>FIND_SCORE_HOME</key><string>%[3]s</string></dict>
<key>LimitLoadToSessionType</key><string>Background</string>
<key>RunAtLoad</key><true/>
<key>StartInterval</key><integer>%[4]d</integer>
<key>ProcessType</key><string>Background</string>
<key>ExitTimeOut</key><integer>30</integer>
<key>Umask</key><integer>63</integer>
<key>StandardOutPath</key><string>/dev/null</string>
<key>StandardErrorPath</key><string>%[5]s</string>
</dict></plist>
`, label, xmlEscape(exe), xmlEscape(dir), minutes*60, xmlEscape(stderrPath))
}

var (
	unloaded          = errors.New("后台任务未加载")
	unloadTimeout     = errors.New("等待后台任务卸载超时，已保留任务定义")
	domainUnavailable = errors.New("launchd 会话域不可用")
)

func legacyDomainFor(domain string) string {
	if uid, ok := strings.CutPrefix(domain, "user/"); ok && uid != "" {
		return "gui/" + uid
	}
	return ""
}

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
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 125 {
		if msg == "" {
			return nil, false, fmt.Errorf("%w: launchctl print: %w", domainUnavailable, err)
		}
		return nil, false, fmt.Errorf("%w: launchctl print: %w %s", domainUnavailable, err, msg)
	}
	if msg == "" {
		return nil, false, fmt.Errorf("launchctl print: %w", err)
	}
	return nil, false, fmt.Errorf("launchctl print: %w %s", err, msg)
}

func launchTopLevel(info []byte) ([]string, string) {
	var lines []string
	var program string
	for _, raw := range strings.Split(string(info), "\n") {
		raw = strings.TrimRight(raw, "\r")
		if !strings.HasPrefix(raw, "\t") || strings.HasPrefix(raw, "\t\t") || strings.HasPrefix(raw, "\t ") {
			continue
		}
		body := raw[1:]
		if strings.HasPrefix(body, "program =") {
			program = strings.TrimPrefix(body[len("program ="):], " ")
			continue
		}
		line := strings.TrimSpace(body)
		if strings.HasPrefix(line, "state =") || strings.HasPrefix(line, "runs =") || strings.HasPrefix(line, "last exit code =") {
			lines = append(lines, line)
		}
	}
	return lines, program
}

func launchSummary(info []byte) []string {
	lines, _ := launchTopLevel(info)
	return lines
}

func (a *app) serviceStatus(path string, def []byte, c config, configErr error, info []byte, loaded bool) error {
	return a.serviceStatusFor(path, def, c, configErr, "", info, loaded, "", nil, false)
}

func (a *app) serviceStatusFor(path string, def []byte, c config, configErr error, domain string, info []byte, loaded bool, legacyDomain string, legacyInfo []byte, legacyLoaded bool) error {
	fmt.Fprintln(a.stdout, "定义文件:", path)
	anyLoaded := loaded || legacyLoaded
	displayInfo := info
	displayDomain := domain
	if !loaded && legacyLoaded {
		displayInfo = legacyInfo
		displayDomain = legacyDomain
	}
	if anyLoaded && displayDomain != "" {
		fmt.Fprintln(a.stdout, "会话域:", displayDomain)
	}
	summaryLines, loadedProgram := launchTopLevel(displayInfo)
	for _, line := range summaryLines {
		fmt.Fprintln(a.stdout, line)
	}
	valid := false
	if configErr != nil {
		fmt.Fprintf(a.stdout, "配置状态: 无效 (%v)\n", configErr)
		if _, readErr := os.Stat(path); errors.Is(readErr, os.ErrNotExist) {
			fmt.Fprintln(a.stdout, "后台任务定义缺失，修复配置后请执行 find-score start")
		}
	} else {
		current, readErr := os.ReadFile(path)
		fileValid := readErr == nil && bytes.Equal(current, def)
		programMatch := !anyLoaded || loadedProgram == "" || loadedProgram == a.exe
		sessionValid := !legacyLoaded
		valid = fileValid && programMatch && sessionValid
		switch {
		case valid:
			fmt.Fprintln(a.stdout, "后台程序:", a.exe)
		case loaded && legacyLoaded:
			fmt.Fprintf(a.stdout, "检测到旧版图形会话 (%s) 中仍有同名任务，请执行 find-score restart 清理\n", legacyDomain)
		case !loaded && legacyLoaded:
			fmt.Fprintf(a.stdout, "后台任务仍在旧版图形会话 (%s) 中运行，请执行 find-score restart 迁移至后台会话\n", legacyDomain)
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
	if !anyLoaded {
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

type launchControl struct {
	run   func(context.Context, ...string) error
	print func(context.Context, string) ([]byte, bool, error)
}

func (ctl launchControl) probeLegacy(ctx context.Context, target string) ([]byte, bool, error) {
	if target == "" {
		return nil, false, nil
	}
	info, loaded, err := ctl.print(ctx, target)
	if errors.Is(err, domainUnavailable) {
		return nil, false, nil
	}
	return info, loaded, err
}

// bootout can finish asynchronously. A failed probe is not evidence that the
// job disappeared, and must not allow the plist to be removed or replaced.
func (ctl launchControl) waitUnloaded(ctx context.Context, target string, allowUnavailable bool) error {
	for i := 0; i <= 10; i++ {
		if i > 0 {
			if err := sleepCtx(ctx, 200*time.Millisecond); err != nil {
				return err
			}
		}
		_, loaded, err := ctl.print(ctx, target)
		if allowUnavailable && errors.Is(err, domainUnavailable) {
			return ctx.Err()
		}
		if err != nil {
			return err
		}
		if !loaded {
			return ctx.Err()
		}
	}
	return unloadTimeout
}

func (ctl launchControl) bootstrap(ctx context.Context, domain, target, path string) error {
	if err := ctl.run(ctx, "enable", target); err != nil {
		return err
	}
	var bootErr error
	for i := range 3 {
		if i > 0 {
			if err := sleepCtx(ctx, time.Duration(i)*300*time.Millisecond); err != nil {
				return err
			}
		}
		if bootErr = ctl.run(ctx, "bootstrap", domain, path); bootErr == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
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
	domain := fmt.Sprintf("user/%d", os.Getuid())
	return a.manageService(ctx, action, path, domain, launchControl{run: launch, print: launchPrint})
}

func (a *app) stopService(ctx context.Context, path, target, legacyTarget string, loaded, legacyLoaded bool, ctl launchControl) error {
	if loaded {
		if err := ctl.run(ctx, "bootout", target); err != nil {
			return err
		}
		if err := ctl.waitUnloaded(ctx, target, false); err != nil {
			return err
		}
	}
	if legacyLoaded {
		if err := ctl.run(ctx, "bootout", legacyTarget); err != nil {
			return err
		}
		if err := ctl.waitUnloaded(ctx, legacyTarget, true); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Fprintln(a.stdout, "后台任务已停止")
	return nil
}

type serviceDeployState struct {
	path           string
	domain         string
	target         string
	legacyDomain   string
	legacyTarget   string
	oldDef         []byte
	hadOld         bool
	installed      bool
	unloadedUser   bool
	unloadedLegacy bool
	ctl            launchControl
}

func (s *serviceDeployState) restore(cause error) error {
	hadLoaded := s.unloadedUser || s.unloadedLegacy
	if !s.hadOld {
		if s.installed {
			if removeErr := os.Remove(s.path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				return fmt.Errorf("%w（清理新定义文件失败: %v）", cause, removeErr)
			}
		}
		if hadLoaded {
			return fmt.Errorf("%w（原定义文件缺失，无法自动恢复，请检查 find-score status）", cause)
		}
		return cause
	}
	if s.installed {
		if err := atomicWrite(s.path, s.oldDef); err != nil {
			return fmt.Errorf("%w（恢复旧定义文件失败: %v）", cause, err)
		}
	}
	if !hadLoaded {
		if s.installed {
			return fmt.Errorf("%w（已恢复旧定义文件）", cause)
		}
		return cause
	}
	restoreDomain, restoreTarget, allowUnavailable := s.domain, s.target, false
	if s.unloadedLegacy && (!s.unloadedUser || !bytes.Contains(s.oldDef, []byte("<string>Background</string>"))) {
		restoreDomain, restoreTarget, allowUnavailable = s.legacyDomain, s.legacyTarget, true
	}
	// Recovery must also work when the original operation was canceled.
	restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !s.installed {
		if err := s.ctl.waitUnloaded(restoreCtx, restoreTarget, allowUnavailable); err != nil {
			if errors.Is(err, unloadTimeout) {
				return fmt.Errorf("%w（原后台任务仍在加载列表中，请检查 find-score status）", cause)
			}
			return fmt.Errorf("%w（无法确认原后台任务状态，请检查 find-score status）", cause)
		}
	}
	if bootErr := s.ctl.bootstrap(restoreCtx, restoreDomain, restoreTarget, s.path); bootErr != nil {
		return fmt.Errorf("%w（已恢复旧定义文件，但重新加载旧任务失败: %v）", cause, bootErr)
	}
	return fmt.Errorf("%w（已恢复原后台任务）", cause)
}

func (a *app) deployService(ctx context.Context, path string, def []byte, domain, target, legacyDomain, legacyTarget string, loaded, legacyLoaded bool, ctl launchControl) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	oldDef, oldReadErr := os.ReadFile(path)
	hadOld := oldReadErr == nil
	if oldReadErr != nil && !errors.Is(oldReadErr, os.ErrNotExist) {
		return oldReadErr
	}
	// Check write and sync before interrupting the current job.
	staged, err := stageFile(path, def)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	state := serviceDeployState{
		path:         path,
		domain:       domain,
		target:       target,
		legacyDomain: legacyDomain,
		legacyTarget: legacyTarget,
		oldDef:       oldDef,
		hadOld:       hadOld,
		ctl:          ctl,
	}
	if loaded {
		if err := ctl.run(ctx, "bootout", target); err != nil {
			if ctx.Err() != nil {
				state.unloadedUser = true
				return state.restore(ctx.Err())
			}
			return err
		}
		state.unloadedUser = true
		if err := ctl.waitUnloaded(ctx, target, false); err != nil {
			return state.restore(err)
		}
	}
	if legacyLoaded {
		if err := ctl.run(ctx, "bootout", legacyTarget); err != nil {
			if ctx.Err() != nil {
				state.unloadedLegacy = true
				return state.restore(ctx.Err())
			}
			return state.restore(err)
		}
		state.unloadedLegacy = true
		if err := ctl.waitUnloaded(ctx, legacyTarget, true); err != nil {
			return state.restore(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return state.restore(err)
	}
	if err := os.Rename(staged, path); err != nil {
		return state.restore(err)
	}
	state.installed = true
	if err := ctl.bootstrap(ctx, domain, target, path); err != nil {
		return state.restore(err)
	}
	fmt.Fprintln(a.stdout, "后台任务已加载:", path)
	return nil
}

func (a *app) manageService(ctx context.Context, action, path, domain string, ctl launchControl) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target := domain + "/" + label
	legacyDomain := legacyDomainFor(domain)
	legacyTarget := ""
	if legacyDomain != "" {
		legacyTarget = legacyDomain + "/" + label
	}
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
		_, err := a.stdout.Write(def)
		return err
	}
	info, loaded, printErr := ctl.print(ctx, target)
	if printErr != nil {
		return printErr
	}
	legacyInfo, legacyLoaded, legacyErr := ctl.probeLegacy(ctx, legacyTarget)
	if legacyErr != nil {
		return legacyErr
	}
	if action == "status" {
		return a.serviceStatusFor(path, def, c, configErr, domain, info, loaded, legacyDomain, legacyInfo, legacyLoaded)
	}
	if action == "stop" {
		return a.stopService(ctx, path, target, legacyTarget, loaded, legacyLoaded, ctl)
	}
	if a.stderr != nil {
		for _, w := range c.Warnings {
			fmt.Fprintln(a.stderr, "⚠️", w)
		}
	}
	return a.deployService(ctx, path, def, domain, target, legacyDomain, legacyTarget, loaded, legacyLoaded, ctl)
}
