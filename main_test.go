package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestCookieImportSignal(t *testing.T) {
	const helper = "FIND_SCORE_TEST_COOKIE_IMPORT"
	if os.Getenv(helper) == "1" {
		os.Args = []string{"find-score", "cookie", "-i"}
		main()
		return
	}
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, sig := range []os.Signal{unix.SIGINT, unix.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCookieImportSignal$")
			cmd.Env = append(os.Environ(), helper+"=1", "FIND_SCORE_HOME="+dir)
			cmd.Dir = dir
			input, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			// Keep stdin open. Writing more than the pipe buffer ensures the
			// subprocess has begun reading before it receives the signal.
			if _, err := input.Write(bytes.Repeat([]byte(" "), maxCookieInputBytes)); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			var exit *exec.ExitError
			if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != 130 {
				t.Fatalf("expected signal exit 130, got %v", err)
			}
			if _, err := os.Stat(filepath.Join(dir, cookieFile)); !os.IsNotExist(err) {
				t.Fatal("canceled import wrote a cookie file")
			}
		})
	}
}

func newTestApp(t *testing.T) (*app, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	dir := t.TempDir()
	a := &app{
		dir:          dir,
		exe:          filepath.Join(dir, "find-score"),
		stdin:        strings.NewReader(""),
		stdout:       &stdout,
		stderr:       &stderr,
		notifyClient: defaultNotifyClient(),
	}
	return a, &stdout, &stderr
}

func TestConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, configFile)
	valid := `{"jwxt":{"username":"2024012345","password":" hidden "},"bark":{"key":"secret"}}`
	if err := atomicWrite(cfgPath, []byte(valid)); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(cfgPath)
	if err != nil || c.Interval != 20 || c.Cooldown != 6 || c.Threshold != 2 || c.Bark.Server != "https://api.day.app" || c.JWXT.Password != " hidden " || c.Bark.TTL != nil || len(c.Warnings) != 0 {
		t.Fatal("defaults", err, c.Warnings)
	}
	// Unknown field triggers non-fatal warning.
	withTypo := `{"jwxt":{"username":"2024012345","password":"pw"},"bark":{"key":"secret","extra":1},"intervel_minutes":10}`
	if err := atomicWrite(cfgPath, []byte(withTypo)); err != nil {
		t.Fatal(err)
	}
	c, err = loadConfig(cfgPath)
	if err != nil || len(c.Warnings) != 1 || !strings.Contains(c.Warnings[0], "intervel_minutes") || !strings.Contains(c.Warnings[0], "bark.extra") {
		t.Fatal("expected unknown field warning", err, c.Warnings)
	}
	for _, bad := range []string{"\xff", "{bad", "null", "[]", `{"users":[]}`, `{"jwxt":null}`, `{"jwxt":{"username":"u","password":"p"},"bark":{"key":"k","TTL":null}}`, `{"jwxt":{"username":"u","password":"p"},"bark":{"key":"k","Server":null}}`} {
		if err = atomicWrite(cfgPath, []byte(bad)); err != nil {
			t.Fatal(err)
		}
		if _, err = loadConfig(cfgPath); err == nil {
			t.Error("bad config accepted:", bad)
		}
	}
	for field, invalid := range map[string][]any{
		"interval_minutes":        {0, -1, 1.5, true, nil, "NaN", "Inf", "0x1p4", "1_0"},
		"alert_failure_threshold": {0, -1, 1.5, true, nil, "invalid", "1_0"},
		"alert_cooldown_hours":    {0, -1, "-Inf", false, nil, "invalid", 1e308, maxCooldownHours + 1, "0x1p2"},
		"heartbeat_url":           {"", nil, 123, "http://a", "https://u:p@a", "https://a#f", "https://a/x y", "https://:443"},
		"key":                     {"", "///", "a/b", "a?b", "#", "a b", "a\nb", nil},
		"ttl":                     {-1, "5", false, nil, 1.5},
		"server":                  {"http://a", "https://[", "https://:443", "https://a:abc", "https://a:65536", "https://a:0", "https://a?secret", "https://u@a", nil},
	} {
		for i, bad := range invalid {
			t.Run(fmt.Sprintf("%s%d", field, i), func(t *testing.T) {
				subPath := filepath.Join(t.TempDir(), configFile)
				var m map[string]any
				if err := json.Unmarshal([]byte(valid), &m); err != nil {
					t.Fatal(err)
				}
				if field == "key" || field == "ttl" || field == "server" {
					m["bark"].(map[string]any)[field] = bad
				} else {
					m[field] = bad
				}
				if err := saveJSON(subPath, m); err != nil {
					t.Fatal(err)
				}
				if _, err := loadConfig(subPath); err == nil {
					t.Fatal("accepted invalid value", bad)
				}
			})
		}
	}
}

func runOut(t *testing.T, a *app, stdout *bytes.Buffer, args ...string) string {
	t.Helper()
	stdout.Reset()
	if err := a.run(context.Background(), args); err != nil {
		t.Fatal(args, err)
	}
	return stdout.String()
}

func TestCLI(t *testing.T) {
	t.Parallel()
	a, stdout, _ := newTestApp(t)
	data := `{"jwxt":{"username":"2024012345","password":"secret"},"bark":{"key":"secret","ttl":0},"interval_minutes":"10","alert_cooldown_hours":"2.5","alert_failure_threshold":3,"heartbeat_url":"https://monitor.test/token?x=secret"}`
	for name, raw := range map[string]string{
		configFile: data,
		cookieFile: `{"_WEU":"secret","GS_SESSIONID":"secret"}`,
		logFile:    "first\nsecond\n",
		statusFile: `{"status":"HEALTHY","last_success_at":"2000-01-01 00:00:00"}`,
	} {
		if err := atomicWrite(a.path(name), []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{"config", "cookie", "check -h", "--version", "--help", "logs -n 1", "logs --lines 0"} {
		got := runOut(t, a, stdout, strings.Fields(cmd)...)
		if got == "" || strings.Contains(got, "secret") || strings.Contains(got, "token") || strings.Contains(got, "2024012345") {
			t.Fatal("empty or unsafe output", cmd, got)
		}
		switch cmd {
		case "config":
			if !strings.Contains(got, "STALE") || !strings.Contains(got, "2024****45") || !strings.Contains(got, "https://monitor.test") {
				t.Error(got)
			}
		case "cookie":
			if !strings.Contains(got, "GS_SESSIONID, _WEU") {
				t.Error("expected sorted cookie names, got:", got)
			}
		case "logs -n 1":
			if got != "second\n" {
				t.Error(got)
			}
		case "logs --lines 0":
			if got != "first\nsecond\n" {
				t.Error(got)
			}
		}
	}
	// Empty log file prints 暂无日志 instead of a blank line.
	if err := atomicWrite(a.path(logFile), []byte("  \n")); err != nil {
		t.Fatal(err)
	}
	if got := runOut(t, a, stdout, "logs"); strings.TrimSpace(got) != "暂无日志" {
		t.Fatal("empty log output:", got)
	}
	for _, args := range []string{"cookie -i --clear", "cookie -i secret", "cookie secret", "logs -n -1", "bad", "check --bad", "--version extra", "--help extra", "help extra"} {
		if !errors.Is(a.run(context.Background(), strings.Fields(args)), usage) {
			t.Fatal(args)
		}
	}
	if _, err := os.Stat(a.path(cookieFile)); err != nil {
		t.Fatal("lost cookies")
	}
	runOut(t, a, stdout, "cookie", "--clear")
	if _, err := os.Stat(a.path(cookieFile)); !os.IsNotExist(err) {
		t.Fatal("clear")
	}
	f, err := a.lock(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = a.lock(context.Background(), 0); !errors.Is(err, unix.EWOULDBLOCK) {
		t.Fatal("missing lock", err)
	}
	if err = a.run(context.Background(), nil); err != nil {
		t.Fatal("contention", err)
	}
	if st, err := a.loadStatus(); err != nil || st.LastSuccess != "2000-01-01 00:00:00" {
		t.Fatal("wrote status under lock")
	}
	if err = os.Remove(a.path(statusFile)); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(a.path(statusFile), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = a.loadStatus(); err == nil {
		t.Fatal("ignored status read error")
	}
}

func TestPlist(t *testing.T) {
	path := "/Users/test/A & B/目录"
	data := plist(path+"/find-score", path, 20)
	var doc struct {
		XMLName xml.Name `xml:"plist"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"A &amp; B", "<integer>1200</integer>", "find-score</string><string>check", "FIND_SCORE_HOME", "<key>LimitLoadToSessionType</key><string>Background</string>", "RunAtLoad", label} {
		if !strings.Contains(string(data), s) {
			t.Fatal(s)
		}
	}
	dir := t.TempDir()
	t.Setenv("FIND_SCORE_HOME", "")
	if err := os.WriteFile(filepath.Join(dir, configFile), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := runtimeDir(dir + "/find-score"); err != nil || got != dir {
		t.Fatal(got, err)
	}
}

func TestDeliver(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	var c config
	c.Bark.Server = "https://notify.test"
	c.Bark.Key = "SUPER_SECRET_KEY"
	zero := 0
	c.Bark.TTL = &zero
	count := 0
	a.notifyClient = &http.Client{Timeout: time.Second, CheckRedirect: noRedirect, Transport: transport(func(r *http.Request) (*http.Response, error) {
		count++
		if r.URL.Host != "notify.test" {
			t.Fatal("followed unsafe redirect")
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "Find-Score/") {
			t.Fatal("missing custom User-Agent:", r.Header.Get("User-Agent"))
		}
		if r.Method == http.MethodGet {
			if r.URL.Path == "/redirect" {
				resp := response(r, 302, "")
				resp.Header.Set("Location", "https://evil.test")
				return resp, nil
			}
			if r.URL.Path == "/ratelimit" && count == 5 {
				return response(r, 429, ""), nil
			}
			return response(r, 204, ""), nil
		}
		if r.URL.Path != "/SUPER_SECRET_KEY/" || r.Method != http.MethodPost {
			t.Fatal("bad request", r.URL.Path, r.Method)
		}
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
			t.Fatal("bad json")
		}
		if m["title"] == "bad-bark" {
			return response(r, 200, `{"code":400,"message":"bad key"}`), nil
		}
		if m["ttl"] != float64(0) || m["level"] != "timeSensitive" || m["sound"] != "alarm" {
			t.Fatal("bad urgent alert", m)
		}
		if count == 1 {
			return response(r, 502, ""), nil
		}
		return response(r, 200, `{"code":200}`), nil
	})}
	ctx := context.Background()
	if err := a.send(ctx, c, notification{Title: alertTitle, Body: "test", Urgent: true}); err != nil || count != 2 {
		t.Fatal("retry", err, count)
	}
	if err := a.deliver(ctx, "https://notify.test/ping?token=SECRET", nil); err != nil {
		t.Fatal("heartbeat", err)
	}
	if err := a.deliver(ctx, "https://notify.test/redirect?token=SECRET", nil); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatal("redirect leaked or succeeded", err)
	}
	if err := a.deliver(ctx, "http://notify.test?token=SECRET", nil); err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Fatal("http allowed or leaked", err)
	}
	// HTTP 429 should be retried.
	if err := a.deliver(ctx, "https://notify.test/ratelimit", nil); err != nil || count != 6 {
		t.Fatal("429 retry failed", err, count)
	}
	// Bark JSON code 400 should fail immediately without leaking key.
	before := count
	err := a.send(ctx, c, notification{Title: "bad-bark", Body: "x"})
	if err == nil || count != before+1 || strings.Contains(err.Error(), "SUPER_SECRET_KEY") || !strings.Contains(err.Error(), "code=400") {
		t.Fatal("bad bark code handling", err, count-before)
	}
}

func TestLogRotationAndTTYError(t *testing.T) {
	t.Parallel()
	a, _, stderr := newTestApp(t)
	a.stderrIsTTY = true
	if err := atomicWrite(a.path(logFile), make([]byte, 2<<20)); err != nil {
		t.Fatal(err)
	}
	closeLog, err := a.openLog()
	if err != nil {
		t.Fatal(err)
	}
	a.logf("rotated")
	a.logError(errors.New("file-only-on-tty"))
	if err = closeLog(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(a.path(logFile) + ".1"); err != nil || info.Size() != 2<<20 {
		t.Fatal(err)
	}
	data, err := os.ReadFile(a.path(logFile))
	if err != nil || !strings.Contains(string(data), "rotated") || !strings.Contains(string(data), "file-only-on-tty") {
		t.Fatal(err, string(data))
	}
	if strings.Contains(stderr.String(), "file-only-on-tty") {
		t.Fatal("logError duplicated error to TTY stderr")
	}
	if !strings.Contains(stderr.String(), "rotated") {
		t.Fatal("expected info log on TTY stderr")
	}
}

func TestCookieImportPreservesOldAndUpdatesJar(t *testing.T) {
	t.Parallel()
	a, stdout, _ := newTestApp(t)
	if err := atomicWrite(a.path(cookieFile), []byte(`{"session":"old"}`)); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"", `[{"value":"missing name"}]`, `[{"name":"a","value":"b","domain":"evil.test"}]`, strings.Repeat("a", maxCookieInputBytes+10)} {
		a.stdin = strings.NewReader(input)
		err := a.run(context.Background(), []string{"cookie", "-i"})
		if err == nil {
			t.Fatal("accepted invalid input")
		}
		if raw, readErr := os.ReadFile(a.path(cookieFile)); readErr != nil || string(raw) != `{"session":"old"}` {
			t.Fatal("lost session", readErr)
		}
	}
	// Successful import with "Cookie: " prefix saves deduplicated + server-refreshed cookies,
	// while assigning TGC to the SSO domain instead of jwxt.
	a.schoolClient = func(cs []cookie) *session {
		return &session{
			Client: &http.Client{
				Jar:           newJar(cs),
				CheckRedirect: noRedirect,
				Transport: transport(func(r *http.Request) (*http.Response, error) {
					if _, err := r.Cookie("TGC"); err == nil {
						t.Fatal("TGC leaked to jwxt host")
					}
					resp := response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[]}}}`)
					resp.Header.Add("Set-Cookie", "_WEU=refreshed; Path=/")
					return resp, nil
				}),
			},
			app: a,
		}
	}
	a.stdin = strings.NewReader("Cookie: _WEU=initial; _WEU=dup; GS_SESSIONID=sid; TGC=sso-ticket")
	stdout.Reset()
	if err := a.run(context.Background(), []string{"cookie", "-i"}); err != nil {
		t.Fatal(err)
	}
	var saved []cookie
	if err := readJSON(a.path(cookieFile), &saved); err != nil {
		t.Fatal(err)
	}
	j := newJar(saved)
	if len(saved) != 3 || j.value("_WEU") != "refreshed" || j.value("GS_SESSIONID") != "sid" || j.value("TGC") != "sso-ticket" {
		t.Fatalf("expected deduplicated + refreshed cookies, got %+v", saved)
	}
	for _, c := range saved {
		if c.Name == "TGC" && c.Domain != ssoDomain {
			t.Fatalf("expected TGC domain %q, got %q", ssoDomain, c.Domain)
		}
	}
}

type chunkedReader struct {
	chunks [][]byte
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if len(r.chunks) == 0 {
		return 0, os.ErrClosed
	}
	n := copy(p, r.chunks[0])
	if n < len(r.chunks[0]) {
		r.chunks[0] = r.chunks[0][n:]
	} else {
		r.chunks = r.chunks[1:]
	}
	return n, nil
}

func TestReadTTYInput(t *testing.T) {
	t.Parallel()
	// Single-line paste exceeding macOS MAX_CANON (1024 bytes) + CRLF Enter.
	long := "Cookie: _WEU=" + strings.Repeat("a", 2500)
	got, err := readTTYInput(&chunkedReader{chunks: [][]byte{[]byte(long), []byte("\r\n")}}, maxCookieInputBytes)
	if err != nil || string(got) != long {
		t.Fatalf("long paste failed: len=%d err=%v", len(got), err)
	}

	// Multi-line JSON pasted across multiple chunks (including chunk ending at newline).
	multi := "[\n  {\"name\": \"_WEU\", \"value\": \"ok\"}\n]"
	got, err = readTTYInput(&chunkedReader{chunks: [][]byte{
		[]byte("[\n"),
		[]byte("  {\"name\": \"_WEU\", \"value\": \"ok\"}\n"),
		[]byte("]\r\n"),
	}}, maxCookieInputBytes)
	if err != nil || strings.TrimSpace(string(got)) != multi {
		t.Fatalf("multi-line JSON paste failed: got=%q err=%v", string(got), err)
	}

	// Bracketed paste markers are stripped cleanly.
	got, err = readTTYInput(&chunkedReader{chunks: [][]byte{
		[]byte("\x1b[200~{\"_WEU\":\"ok\"}\x1b[201~\r"),
	}}, maxCookieInputBytes)
	if err != nil || string(got) != `{"_WEU":"ok"}` {
		t.Fatalf("bracketed paste failed: got=%q err=%v", string(got), err)
	}

	// Backspace removes full UTF-8 rune and Ctrl+D submits.
	got, err = readTTYInput(&chunkedReader{chunks: [][]byte{
		[]byte("ab中\x7fc\x04"),
	}}, maxCookieInputBytes)
	if err != nil || string(got) != "abc" {
		t.Fatalf("backspace/Ctrl+D failed: got=%q err=%v", string(got), err)
	}

	// Incomplete JSON submits on double Enter instead of hanging.
	got, err = readTTYInput(&chunkedReader{chunks: [][]byte{
		[]byte("[{\"name\":"),
		[]byte("\r"),
		[]byte("\r"),
	}}, maxCookieInputBytes)
	if err != nil || strings.TrimSpace(string(got)) != `[{"name":` {
		t.Fatalf("incomplete JSON double-enter failed: got=%q err=%v", string(got), err)
	}

	// Ctrl+C returns context.Canceled immediately.
	if _, err := readTTYInput(&chunkedReader{chunks: [][]byte{[]byte("abc\x03")}}, maxCookieInputBytes); !errors.Is(err, context.Canceled) {
		t.Fatalf("Ctrl+C expected context.Canceled, got %v", err)
	}

	// Exceeding limit fails cleanly.
	if _, err := readTTYInput(&chunkedReader{chunks: [][]byte{[]byte(strings.Repeat("x", 100))}}, 32); err == nil {
		t.Fatal("expected size limit error")
	}
}

func TestLaunchSummaryAndServiceStatus(t *testing.T) {
	t.Parallel()
	sample := []byte(`gui/501/com.hhhhollow.gradeMonitor = {
	active count = 0
	type = LaunchAgent
	state = not running
	inherited environment = {
		BASH_FUNC_test%% => () {
			echo ok
		}
	}
	runs = 276
	last exit code = 0

	resource coalition = {
		ID = 2246491
		state = active
	}

	jetsam coalition = {
		ID = 2246492
		state = active
	}
}
`)
	gotLines, _ := launchTopLevel(sample)
	wantLines := []string{"state = not running", "runs = 276", "last exit code = 0"}
	if strings.Join(gotLines, "\n") != strings.Join(wantLines, "\n") {
		t.Fatalf("launchTopLevel = %q, want %q", gotLines, wantLines)
	}

	a, stdout, _ := newTestApp(t)
	plistPath := a.path(label + ".plist")
	c := config{Interval: 5}
	def := plist(a.exe, a.dir, c.Interval)
	if err := atomicWrite(plistPath, def); err != nil {
		t.Fatal(err)
	}
	if err := saveJSON(a.path(statusFile), status{State: "HEALTHY", LastSuccess: time.Now().Format(time.DateTime)}); err != nil {
		t.Fatal(err)
	}

	// Healthy + matching plist.
	job := launchJob{domain: "user/501", info: sample, loaded: true}
	if err := a.serviceStatus(plistPath, def, c, nil, job, launchJob{}); err != nil {
		t.Fatalf("expected healthy status, got %v", err)
	}
	if strings.Contains(stdout.String(), "state = active") || !strings.Contains(stdout.String(), "state = not running") || !strings.Contains(stdout.String(), "后台程序:") {
		t.Fatalf("unexpected healthy output:\n%s", stdout.String())
	}

	// Invalid config with existing plist must not misdirect user to run restart.
	stdout.Reset()
	cfgErr := errors.New("bad config")
	if err := a.serviceStatus(plistPath, def, config{}, cfgErr, job, launchJob{}); !errors.Is(err, cfgErr) {
		t.Fatalf("expected configErr, got %v", err)
	}
	if strings.Contains(stdout.String(), "find-score restart") || !strings.Contains(stdout.String(), "配置状态: 无效") {
		t.Fatalf("unexpected invalid-config output:\n%s", stdout.String())
	}

	// Stale plist prompts restart.
	stdout.Reset()
	if err := atomicWrite(plistPath, []byte("outdated")); err != nil {
		t.Fatal(err)
	}
	if err := a.serviceStatus(plistPath, def, c, nil, job, launchJob{}); err == nil {
		t.Fatal("expected error for outdated plist")
	}
	if !strings.Contains(stdout.String(), "find-score restart") {
		t.Fatalf("expected restart hint, got:\n%s", stdout.String())
	}

	// Unloaded job returns unloaded sentinel error even if log path is unreadable.
	stdout.Reset()
	if err := os.Mkdir(a.path(logFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := a.serviceStatus(plistPath, def, c, nil, launchJob{}, launchJob{}); !errors.Is(err, unloaded) {
		t.Fatalf("expected unloaded, got %v", err)
	}
	if err := os.Remove(a.path(logFile)); err != nil {
		t.Fatal(err)
	}

	// Loaded program mismatch against current executable triggers restart hint and error.
	stdout.Reset()
	if err := atomicWrite(plistPath, def); err != nil {
		t.Fatal(err)
	}
	wrongProg := []byte("gui/501/test = {\n\tstate = not running\n\tprogram = /old/find-score\n\truns = 5\n\tlast exit code = 0\n}\n")
	wrongJob := launchJob{domain: "user/501", info: wrongProg, loaded: true}
	if err := a.serviceStatus(plistPath, def, c, nil, wrongJob, launchJob{}); err == nil || !strings.Contains(stdout.String(), "find-score restart") {
		t.Fatalf("expected program mismatch error, got err=%v out=%s", err, stdout.String())
	}

	// Invalid status.json payloads (truncated, wrong type, missing state, far future) all fail status check.
	for _, raw := range []string{`{"status":"UNHEALTHY",`, `{"status":"UNHEALTHY","consecutive_failures":"3"}`, `{"last_success_at":"2000-01-01 10:00:00"}`, `{"status":"HEALTHY","last_success_at":"2090-12-01 10:00:00"}`} {
		stdout.Reset()
		if err := atomicWrite(a.path(statusFile), []byte(raw)); err != nil {
			t.Fatal(err)
		}
		if err := a.serviceStatus(plistPath, def, c, nil, job, launchJob{}); err == nil {
			t.Fatalf("status succeeded with invalid health data %s: %s", raw, stdout.String())
		}
	}
}

func TestAccountSwitchIsolation(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	score := 90
	var pushes []string
	a.schoolClient = func(cs []cookie) *session {
		return &session{
			app: a,
			Client: &http.Client{
				Jar:           newJar(cs),
				CheckRedirect: noRedirect,
				Transport: transport(func(r *http.Request) (*http.Response, error) {
					if r.URL.String() != listURL {
						return response(r, 403, ""), nil
					}
					if ck, err := r.Cookie("_WEU"); err == nil && ck.Value == "user-A" {
						return response(r, 200, fmt.Sprintf(`{"code":"0","datas":{"cxwdcj":{"rows":[{"XNXQDM":"T","KCH":"CS","KCM":"A-ONLY","XSZCJ":"%d"}]}}}`, score)), nil
					}
					return response(r, 401, ""), nil
				}),
			},
		}
	}
	a.notifyClient = &http.Client{
		CheckRedirect: noRedirect,
		Transport: transport(func(r *http.Request) (*http.Response, error) {
			pushes = append(pushes, r.URL.Path)
			return response(r, 200, `{"code":200}`), nil
		}),
	}
	if err := atomicWrite(a.path(cookieFile), []byte(`{"_WEU":"user-A"}`)); err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"A","password":"pw"},"bark":{"key":"destA"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := a.run(context.Background(), []string{"check"}); err != nil {
		t.Fatal(err)
	}
	pushes = nil
	if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"B","password":"pw"},"bark":{"key":"destB"}}`)); err != nil {
		t.Fatal(err)
	}
	score = 95
	if err := a.run(context.Background(), []string{"check"}); err == nil {
		t.Fatal("account B reused account A session")
	}
	if len(pushes) != 0 {
		t.Fatalf("sent notification after switching to unauthenticated account B: %v", pushes)
	}
	// Switching back to A restores A's archived session and cache cleanly.
	if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"A","password":"pw"},"bark":{"key":"destA"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := a.run(context.Background(), []string{"check"}); err != nil {
		t.Fatalf("switching back to A failed: %v", err)
	}
	if len(pushes) != 1 || pushes[0] != "/destA/" {
		t.Fatalf("expected restored A update to /destA/, got %v", pushes)
	}

	// cookie view / cookie --clear / cookie -i with partial config or mismatched XH must never leak or clobber A's session.
	var stdout bytes.Buffer
	a.stdout = &stdout
	if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"B"}}`)); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := a.run(context.Background(), []string{"cookie"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "尚未创建 Cookie 文件") {
		t.Fatalf("account B saw account A cookies: %s", stdout.String())
	}
	if err := a.run(context.Background(), []string{"cookie", "--clear"}); err != nil {
		t.Fatal(err)
	}
	// Importing a cookie whose response XH belongs to A while config username is B must fail without overwriting.
	a.schoolClient = func(cs []cookie) *session {
		return &session{
			app: a,
			Client: &http.Client{
				Jar:           newJar(cs),
				CheckRedirect: noRedirect,
				Transport: transport(func(r *http.Request) (*http.Response, error) {
					return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[{"XH":"A","KCH":"CS","XSZCJ":"90"}]}}}`), nil
				}),
			},
		}
	}
	a.stdin = strings.NewReader("_WEU=wrong-owner")
	if err := a.run(context.Background(), []string{"cookie", "-i"}); err == nil {
		t.Fatal("accepted cookie belonging to another XH")
	}
	// Switch back to A and verify A's archived cookie survived B's --clear and failed import.
	if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"A","password":"pw"},"bark":{"key":"destA"}}`)); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := a.run(context.Background(), []string{"cookie"}); err != nil || !strings.Contains(stdout.String(), "_WEU=true") {
		t.Fatalf("account A archived cookie lost: err=%v out=%s", err, stdout.String())
	}
}

func TestConfigPermissionsAndConfiguredUsername(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	cfgPath := a.path(configFile)
	valid := []byte(`{"jwxt":{"username":"2024012345","password":"pw"},"bark":{"key":"secret"}}`)
	if err := os.WriteFile(cfgPath, valid, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfgPath, 0644); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(c.Warnings, "\n"), "chmod 600") {
		t.Fatalf("expected loose permission warning, got %v", c.Warnings)
	}
	if err := os.Chmod(cfgPath, 0600); err != nil {
		t.Fatal(err)
	}
	c, err = loadConfig(cfgPath)
	if err != nil || len(c.Warnings) != 0 {
		t.Fatalf("unexpected warnings for 0600 config: err=%v warnings=%v", err, c.Warnings)
	}
	for _, raw := range []string{`{"jwxt":null}`, `{}`, `null`} {
		if err := atomicWrite(cfgPath, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		if _, err := a.configuredUsername(); err == nil {
			t.Fatalf("configuredUsername accepted %s", raw)
		}
	}
}

func TestCLIRefactorRegressions(t *testing.T) {
	t.Parallel()
	// mask covers short, boundary, and UTF-8 strings.
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"1234", "****"},
		{"12345", "12*45"},
		{"123456", "123*56"},
		{"2024012345", "2024****45"},
		{"学生202401", "学生20**01"},
	} {
		if got := mask(tc.in); got != tc.want {
			t.Errorf("mask(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	// Reading the tail keeps empty lines and normalizes CRLF.
	a, stdout, _ := newTestApp(t)
	if err := atomicWrite(a.path(logFile), []byte("line1\r\n\r\nline2\r\n")); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[string]string{"0": "line1\n\nline2\n", "1": "line2\n", "2": "\nline2\n", "30": "line1\n\nline2\n"} {
		if got := runOut(t, a, stdout, "logs", "-n", n); got != want {
			t.Fatalf("logs -n %s = %q, want %q", n, got, want)
		}
	}

	// test-notify command succeeds and fails cleanly.
	if err := atomicWrite(a.path(configFile), []byte(`{"jwxt":{"username":"2024012345","password":"pw"},"bark":{"key":"TEST_KEY","server":"https://notify.test"}}`)); err != nil {
		t.Fatal(err)
	}
	failPush := false
	a.notifyClient = &http.Client{CheckRedirect: noRedirect, Transport: transport(func(r *http.Request) (*http.Response, error) {
		if failPush {
			return response(r, 400, ""), nil
		}
		return response(r, 200, `{"code":200}`), nil
	})}
	if got := runOut(t, a, stdout, "test-notify"); !strings.Contains(got, "发送成功") {
		t.Fatalf("unexpected test-notify output: %q", got)
	}
	failPush = true
	if err := a.run(context.Background(), []string{"test-notify"}); err == nil || strings.Contains(err.Error(), "TEST_KEY") {
		t.Fatalf("unexpected test-notify error: %v", err)
	}

	// cookie summary treats empty _WEU/GS_SESSIONID values as absent.
	if err := atomicWrite(a.path(cookieFile), []byte(`{"_WEU":"","GS_SESSIONID":"sid"}`)); err != nil {
		t.Fatal(err)
	}
	if got := runOut(t, a, stdout, "cookie"); !strings.Contains(got, "_WEU=false, GS_SESSIONID=true") {
		t.Fatalf("empty _WEU reported as present: %q", got)
	}

	// readCookieInput with stdinIsTTY=true and non-file reader falls back safely to stream reading.
	a.stdinIsTTY = true
	a.stdin = strings.NewReader("_WEU=stream-fallback")
	raw, err := a.readCookieInput(context.Background())
	if err != nil || string(raw) != "_WEU=stream-fallback" {
		t.Fatalf("non-file TTY fallback failed: raw=%q err=%v", string(raw), err)
	}
}

func TestDeliverDeadlineAndMalformedReplies(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	hits := 0
	a.notifyClient = &http.Client{CheckRedirect: noRedirect, Transport: transport(func(r *http.Request) (*http.Response, error) {
		hits++
		return nil, context.DeadlineExceeded
	})}
	c := config{Bark: barkConfig{Server: "https://notify.test", Key: "SECRET_KEY"}}
	err := a.send(ctx, c, notification{Title: "t", Body: "b"})
	if !errors.Is(err, context.DeadlineExceeded) || hits > 1 || strings.Contains(err.Error(), "SECRET_KEY") {
		t.Fatalf("expired caller context mishandled: err=%v hits=%d", err, hits)
	}

	// Oversized and invalid JSON replies are rejected without leaking key.
	for name, body := range map[string]string{
		"invalid-json": "not-json",
		"oversized":    strings.Repeat("a", maxNotifyReplyBytes+10),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a2, _, _ := newTestApp(t)
			a2.notifyClient = &http.Client{CheckRedirect: noRedirect, Transport: transport(func(r *http.Request) (*http.Response, error) {
				return response(r, 200, body), nil
			})}
			if err := a2.send(context.Background(), c, notification{Title: "t", Body: "b"}); err == nil || strings.Contains(err.Error(), "SECRET_KEY") {
				t.Fatalf("bad bark reply accepted or leaked key: err=%v", err)
			}
		})
	}
}

func TestRuntimeDirTildeExpansion(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip(err)
	}
	t.Setenv("FIND_SCORE_HOME", "~")
	if got, err := runtimeDir("/nonexistent/find-score"); err != nil || got != home {
		t.Fatalf("runtimeDir(~) = %q (%v), want %q", got, err, home)
	}
	t.Setenv("FIND_SCORE_HOME", "~/Find-Score-Custom")
	want := filepath.Join(home, "Find-Score-Custom")
	if got, err := runtimeDir("/nonexistent/find-score"); err != nil || got != want {
		t.Fatalf("runtimeDir(~/...) = %q (%v), want %q", got, err, want)
	}
}
