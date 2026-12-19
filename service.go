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
	info, err := exec.CommandContext(ctx, "/bin/launchctl", "print", target).Output()
	if err == nil {
		return info, true, nil
	}
	if ctx.Err() != nil {
		return nil, false, ctx.Err()
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if msg := strings.TrimSpace(string(exit.Stderr)); msg != "" {
			err = fmt.Errorf("%w %s", err, msg)
		}
		switch exit.ExitCode() {
		case 113, 3:
			return nil, false, nil
		case 125:
			return nil, false, fmt.Errorf("%w: launchctl print: %w", domainUnavailable, err)
		}
	}
	return nil, false, fmt.Errorf("launchctl print: %w", err)
}

func launchTopLevel(info []byte) ([]string, string) {
	var lines []string
	var program string
	for raw := range strings.SplitSeq(string(info), "\n") {
		raw = strings.TrimRight(raw, "\r")
		if !strings.HasPrefix(raw, "\t") || strings.HasPrefix(raw, "\t\t") || strings.HasPrefix(raw, "\t ") {
			continue
		}
		body := raw[1:]
		if value, ok := strings.CutPrefix(body, "program ="); ok {
			program = strings.TrimPrefix(value, " ")
			continue
		}
		line := strings.TrimSpace(body)
		if strings.HasPrefix(line, "state =") || strings.HasPrefix(line, "runs =") || strings.HasPrefix(line, "last exit code =") {
			lines = append(lines, line)
		}
	}
	return lines, program
}

type launchJob struct {
	domain           string
	info             []byte
	loaded           bool
	bootoutRequested bool
}

func (j launchJob) target() string { return j.domain + "/" + label }

func (a *app) serviceStatus(path string, def []byte, c config, configErr error, current, legacy launchJob) error {
	fmt.Fprintln(a.stdout, "定义文件:", path)
	job := current
	if !current.loaded && legacy.loaded {
		job = legacy
	}
	if job.loaded {
		fmt.Fprintln(a.stdout, "会话域:", job.domain)
	}
	summaryLines, loadedProgram := launchTopLevel(job.info)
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
		data, readErr := os.ReadFile(path)
		fileValid := readErr == nil && bytes.Equal(data, def)
		programMatch := !job.loaded || loadedProgram == "" || loadedProgram == a.exe
		valid = fileValid && programMatch && !legacy.loaded
		switch {
		case valid:
			fmt.Fprintln(a.stdout, "后台程序:", a.exe)
		case current.loaded && legacy.loaded:
			fmt.Fprintf(a.stdout, "检测到旧版图形会话 (%s) 中仍有同名任务，请执行 find-score restart 清理\n", legacy.domain)
		case legacy.loaded:
			fmt.Fprintf(a.stdout, "后台任务仍在旧版图形会话 (%s) 中运行，请执行 find-score restart 迁移至后台会话\n", legacy.domain)
		case fileValid:
			fmt.Fprintln(a.stdout, "已加载程序:", loadedProgram)
			fmt.Fprintln(a.stdout, "定义文件程序:", a.exe)
			fmt.Fprintln(a.stdout, "已加载后台程序与当前版本不一致，请执行 find-score restart")
		default:
			fmt.Fprintln(a.stdout, "后台任务定义缺失或已过期，请执行 find-score restart")
		}
	}
	ok, healthErr := a.printHealthFor(c.Interval, c.JWXT.Username)
	fmt.Fprintln(a.stdout, "=== 最近日志 ===")
	logErr := a.logs(15)
	if logErr != nil {
		fmt.Fprintf(a.stdout, "读取日志失败: %v\n", logErr)
	}
	if !job.loaded {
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
	return logErr
}

type launchControl struct {
	run   func(context.Context, ...string) error
	print func(context.Context, string) ([]byte, bool, error)
}

type serviceState struct {
	path              string
	ctl               launchControl
	current, legacy   launchJob
	oldDef            []byte
	hadOld, installed bool
}

func (s *serviceState) probe(ctx context.Context, job *launchJob) error {
	info, loaded, err := s.ctl.print(ctx, job.target())
	if job == &s.legacy && errors.Is(err, domainUnavailable) {
		info, loaded, err = nil, false, nil
	}
	job.info, job.loaded = info, loaded
	return err
}

// bootout can finish asynchronously. A failed probe is not evidence that the
// job disappeared, and must not allow the plist to be removed or replaced.
func (s *serviceState) waitUnloaded(ctx context.Context, job *launchJob) error {
	for i := 0; i <= 10; i++ {
		if i > 0 {
			if err := sleepCtx(ctx, 200*time.Millisecond); err != nil {
				return err
			}
		}
		if err := s.probe(ctx, job); err != nil {
			return err
		}
		if !job.loaded {
			return ctx.Err()
		}
	}
	return unloadTimeout
}

func (ctl launchControl) bootstrap(ctx context.Context, job launchJob, path string) error {
	if err := ctl.run(ctx, "enable", job.target()); err != nil {
		return err
	}
	var bootErr error
	for i := range 3 {
		if i > 0 {
			if err := sleepCtx(ctx, time.Duration(i)*300*time.Millisecond); err != nil {
				return err
			}
		}
		if bootErr = ctl.run(ctx, "bootstrap", job.domain, path); bootErr == nil {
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

func (s *serviceState) unload(ctx context.Context) error {
	for _, job := range []*launchJob{&s.current, &s.legacy} {
		if !job.loaded {
			continue
		}
		err := s.ctl.run(ctx, "bootout", job.target())
		if err != nil && ctx.Err() == nil {
			return err
		}
		// A canceled launchctl may already have submitted the bootout.
		job.bootoutRequested = true
		if err != nil {
			return ctx.Err()
		}
		if err := s.waitUnloaded(ctx, job); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *serviceState) restore(cause error) error {
	hadLoaded := s.current.bootoutRequested || s.legacy.bootoutRequested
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
	job := &s.current
	if s.legacy.bootoutRequested && (!s.current.bootoutRequested || !bytes.Contains(s.oldDef, []byte("<string>Background</string>"))) {
		job = &s.legacy
	}
	// Recovery must also work when the original operation was canceled.
	restoreCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !s.installed {
		if err := s.waitUnloaded(restoreCtx, job); err != nil {
			if errors.Is(err, unloadTimeout) {
				return fmt.Errorf("%w（原后台任务仍在加载列表中，请检查 find-score status）", cause)
			}
			return fmt.Errorf("%w（无法确认原后台任务状态，请检查 find-score status）", cause)
		}
	}
	if bootErr := s.ctl.bootstrap(restoreCtx, *job, s.path); bootErr != nil {
		return fmt.Errorf("%w（已恢复旧定义文件，但重新加载旧任务失败: %v）", cause, bootErr)
	}
	return fmt.Errorf("%w（已恢复原后台任务）", cause)
}

func (s *serviceState) deploy(ctx context.Context, def []byte) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	var err error
	s.oldDef, err = os.ReadFile(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	s.hadOld = err == nil
	// Check write and sync before interrupting the current job.
	staged, err := stageFile(s.path, def)
	if err != nil {
		return err
	}
	defer os.Remove(staged)
	if err := s.unload(ctx); err != nil {
		return s.restore(err)
	}
	if err := os.Rename(staged, s.path); err != nil {
		return s.restore(err)
	}
	s.installed = true
	if err := s.ctl.bootstrap(ctx, s.current, s.path); err != nil {
		return s.restore(err)
	}
	return nil
}

func (a *app) manageService(ctx context.Context, action, path, domain string, ctl launchControl) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c, configErr := loadConfig(a.path(configFile))
	if configErr != nil {
		if action != "stop" && action != "status" {
			return configErr
		}
		c.Interval = defaultInterval
	}
	def := plist(a.exe, a.dir, c.Interval)
	if action == "render" {
		_, err := a.stdout.Write(def)
		return err
	}
	s := serviceState{path: path, ctl: ctl}
	s.current.domain = domain
	s.legacy.domain = legacyDomainFor(domain)
	for _, job := range []*launchJob{&s.current, &s.legacy} {
		if job.domain == "" {
			continue
		}
		if err := s.probe(ctx, job); err != nil {
			return err
		}
	}
	switch action {
	case "status":
		return a.serviceStatus(path, def, c, configErr, s.current, s.legacy)
	case "stop":
		if err := s.unload(ctx); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Fprintln(a.stdout, "后台任务已停止")
	default:
		for _, w := range c.Warnings {
			fmt.Fprintln(a.stderr, "⚠️", w)
		}
		if err := s.deploy(ctx, def); err != nil {
			return err
		}
		fmt.Fprintln(a.stdout, "后台任务已加载:", path)
	}
	return nil
}
