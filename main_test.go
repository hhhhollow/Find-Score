package main

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	valid := `{"jwxt":{"username":"2024012345","password":" hidden "},"bark":{"key":"secret"}}`
	if err := atomicWrite(configFile, []byte(valid)); err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig()
	if err != nil || c.Interval != 20 || c.Cooldown != 6 || c.Threshold != 2 || c.Bark.Server != "https://api.day.app" || c.JWXT.Password != " hidden " || c.Bark.TTL != nil {
		t.Fatal("defaults", err)
	}
	for _, bad := range []string{"\xff", "null", "[]", `{"users":[]}`, `{"jwxt":null}`} {
		if err = atomicWrite(configFile, []byte(bad)); err != nil {
			t.Fatal(err)
		}
		if _, err = loadConfig(); err == nil {
			t.Error("bad config accepted")
		}
	}
	for field, invalid := range map[string][]any{
		"interval_minutes":        {0, -1, 1.5, true, nil, "NaN", "Inf"},
		"alert_failure_threshold": {0, -1, 1.5, true, nil, "invalid"},
		"alert_cooldown_hours":    {0, -1, "-Inf", false, nil, "invalid"},
		"heartbeat_url":           {"", nil, 123, "http://a", "https://u:p@a", "https://a#f", "https://a/x y", "https://:443"},
		"key":                     {"", "///", "a/b", "a?b", "#", nil},
		"ttl":                     {-1, "5", false, nil, 1.5},
		"server":                  {"http://a", "https://[", "https://:443", "https://a:abc", "https://a:65536", "https://a:0", "https://a?secret", "https://u@a", nil},
	} {
		for i, bad := range invalid {
			t.Run(fmt.Sprintf("%s%d", field, i), func(t *testing.T) {
				var m map[string]any
				if err := json.Unmarshal([]byte(valid), &m); err != nil {
					t.Fatal(err)
				}
				if field == "key" || field == "ttl" || field == "server" {
					m["bark"].(map[string]any)[field] = bad
				} else {
					m[field] = bad
				}
				if err := saveJSON(configFile, m); err != nil {
					t.Fatal(err)
				}
				if _, err := loadConfig(); err == nil {
					t.Fatal("accepted invalid value", bad)
				}
			})
		}
	}
}

func output(t *testing.T, args ...string) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prev := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = prev; r.Close() }()
	err = run(args)
	w.Close()
	if err != nil {
		t.Fatal(args, err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestCLI(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("FIND_SCORE_HOME", dir)
	data := `{"jwxt":{"username":"2024012345","password":"secret"},"bark":{"key":"secret","ttl":0},"interval_minutes":"10","alert_cooldown_hours":"2.5","alert_failure_threshold":3,"heartbeat_url":"https://monitor.test/token?x=secret"}`
	for path, raw := range map[string]string{configFile: data, cookieFile: `{"_WEU":"secret","GS_SESSIONID":"secret"}`, logFile: "first\nsecond\n", statusFile: `{"status":"HEALTHY","last_success_at":"2000-01-01 00:00:00"}`} {
		if err := atomicWrite(path, []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{"config", "cookie", "check -h", "--version", "--help", "logs -n 1", "logs --lines 0"} {
		got := output(t, strings.Fields(cmd)...)
		if got == "" || strings.Contains(got, "secret") || strings.Contains(got, "token") || strings.Contains(got, "2024012345") {
			t.Fatal("empty or unsafe output", cmd)
		}
		switch cmd {
		case "config":
			if !strings.Contains(got, "STALE") || !strings.Contains(got, "2024****45") || !strings.Contains(got, "https://monitor.test") {
				t.Error(got)
			}
		case "cookie":
			if !strings.Contains(got, "_WEU") {
				t.Error(got)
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
	for _, args := range []string{"cookie -i --clear", "cookie -i secret", "cookie secret", "logs -n -1", "bad", "check --bad"} {
		if !errors.Is(run(strings.Fields(args)), usage) {
			t.Fatal(args)
		}
	}
	if _, err := os.Stat(cookieFile); err != nil {
		t.Fatal("lost cookies")
	}
	output(t, "cookie", "--clear")
	if _, err := os.Stat(cookieFile); !os.IsNotExist(err) {
		t.Fatal("clear")
	}
	f, err := lock(0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = lock(0); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal("missing lock", err)
	}
	if err = run(nil); err != nil {
		t.Fatal("contention", err)
	}
	if st, err := loadStatus(); err != nil || st.LastSuccess != "2000-01-01 00:00:00" {
		t.Fatal("wrote status under lock")
	}
	if err = os.Remove(statusFile); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(statusFile, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = loadStatus(); err == nil {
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
	for _, s := range []string{"A &amp; B", "<integer>1200</integer>", "find-score</string><string>check", "FIND_SCORE_HOME", "RunAtLoad", label} {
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
	prev := notifyClient
	defer func() { notifyClient = prev }()
	var c config
	c.Bark.Server = "https://notify.test"
	c.Bark.Key = "key"
	zero := 0
	c.Bark.TTL = &zero
	count := 0
	notifyClient = &http.Client{Timeout: time.Second, CheckRedirect: noRedirect, Transport: transport(func(r *http.Request) (*http.Response, error) {
		count++
		if r.URL.Host != "notify.test" {
			t.Fatal("followed unsafe redirect")
		}
		if r.Method == "GET" {
			if r.URL.Path == "/redirect" {
				resp := response(r, 302, "")
				resp.Header.Set("Location", "https://evil.test")
				return resp, nil
			}
			return response(r, 204, ""), nil
		}
		if r.URL.Path != "/key/" || r.Method != "POST" {
			t.Fatal("bad request")
		}
		var m map[string]any
		if err := json.NewDecoder(r.Body).Decode(&m); err != nil || m["ttl"] != float64(0) || m["level"] != "timeSensitive" || m["sound"] != "alarm" {
			t.Fatal("bad alert")
		}
		if count == 1 {
			return response(r, 502, ""), nil
		}
		return response(r, 200, `{"code":200}`), nil
	})}
	if !c.send(alertTitle, "test") || count != 2 {
		t.Fatal("retry")
	}
	if !deliver("https://notify.test/ping", nil) || deliver("https://notify.test/redirect", nil) || deliver("http://notify.test", nil) || count != 4 {
		t.Fatal("heartbeat")
	}
}

func TestLogRotation(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := atomicWrite(logFile, make([]byte, 2<<20)); err != nil {
		t.Fatal(err)
	}
	defer log.SetOutput(log.Writer())
	f, err := openLog()
	if err != nil {
		t.Fatal(err)
	}
	log.Print("rotated")
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(logFile + ".1"); err != nil || info.Size() != 2<<20 {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(logFile); err != nil || !strings.Contains(string(data), "rotated") {
		t.Fatal(err)
	}
}

func TestCookieImportPreservesOld(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("FIND_SCORE_HOME", dir)
	if err := atomicWrite(cookieFile, []byte(`{"session":"old"}`)); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"", `[{"value":"missing name"}]`, `[{"name":"a","value":"b","domain":"evil.test"}]`} {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = w.WriteString(input); err != nil {
			t.Fatal(err)
		}
		w.Close()
		orig := os.Stdin
		os.Stdin = r
		err = run([]string{"cookie", "-i"})
		os.Stdin = orig
		r.Close()
		if !errors.Is(err, errCookie) {
			t.Fatal(err)
		}
		if raw, err := os.ReadFile(cookieFile); err != nil || string(raw) != `{"session":"old"}` {
			t.Fatal("lost session", err)
		}
	}
}
