package main

import (
	"errors"
	"maps"
	"os"
	"strings"
	"testing"
	"time"
)

func TestChanges(t *testing.T) {
	t.Chdir(t.TempDir())
	c := config{}
	c.JWXT.Username = "2024012345"
	s := newSession(nil)
	ok := false
	calls := 0
	send := func(title, body string) bool { calls++; return ok }
	gs := []grade{{Term: "2025-2026-2", Name: "课程", No: "CS", Score: "55", Credit: "2", ID: "a"}}
	if _, err := s.compare(c, nil, false, send); err == nil || calls != 0 {
		t.Fatal("empty response")
	}
	if _, err := s.compare(c, gs, false, send); err == nil {
		t.Fatal("failed initialize")
	}
	if _, err := os.Stat(cacheFile); !os.IsNotExist(err) {
		t.Fatal("cache written")
	}
	ok = true
	if _, err := s.compare(c, gs, false, send); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(cacheFile)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("permissions")
	}
	gs = append(gs, grade{Term: gs[0].Term, Name: "课程", No: "CS", ID: "b", Score: "75", Credit: "1"})
	gs[0], gs[1] = gs[1], gs[0]
	body, err := s.compare(c, gs, false, send)
	if err != nil || !strings.Contains(body, "新成绩 1 门") || !strings.Contains(body, "大二第二学期") || !strings.Contains(body, "总成绩：75") || strings.Contains(body, "55 →") {
		t.Fatal(body, err)
	}
	var old map[string]string
	if err := readJSON(cacheFile, &old); err != nil || !maps.Equal(old, map[string]string{"2025-2026-2|CS": "55", "2025-2026-2|CS|b": "75"}) {
		t.Fatal(old, err)
	}
	gs[0], gs[1] = gs[1], gs[0]
	calls = 0
	if body, err = s.compare(c, gs, false, send); err != nil || calls != 0 || !strings.Contains(body, "总加权 61.67") {
		t.Fatal(body, err)
	}
	ok = false
	if body, err = s.compare(c, gs, true, send); err != nil || calls != 1 || !strings.Contains(body, "推送失败") {
		t.Fatal(body, err)
	}
	gs[1].Score = "80"
	if _, err = s.compare(c, gs, false, send); err == nil {
		t.Fatal("lost notification")
	}
	var after map[string]string
	if err = readJSON(cacheFile, &after); err != nil || !maps.Equal(old, after) {
		t.Fatal("cache advanced on failure")
	}
	ok = true
	if body, err = s.compare(c, gs, false, send); err != nil || !strings.Contains(body, "75 → 80") {
		t.Fatal(body, err)
	}
	if average([]grade{{Credit: "0", Score: "100"}, {Credit: "1", Score: "通过"}, {Credit: "NaN", Score: "1"}}) != "" {
		t.Fatal("bad weights")
	}
	if err = os.Remove(cacheFile); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(cacheFile, 0700); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if _, err = s.compare(c, gs, false, send); err == nil || calls != 0 {
		t.Fatal("read failure reset baseline")
	}
}

func TestAlerts(t *testing.T) {
	c := config{Threshold: 2, Cooldown: 6}
	var st status
	now := time.Now()
	var sent []string
	send := func(title, body string) bool { sent = append(sent, title); return true }
	fail := errors.New("failed")
	st.update(c, fail, now, send)
	if len(sent) != 0 || st.Failures != 1 {
		t.Fatal(st)
	}
	st.update(c, fail, now, send)
	st.update(c, fail, now.Add(time.Hour), send)
	if len(sent) != 1 || sent[0] != alertTitle || st.Failures != 3 {
		t.Fatal(st)
	}
	st.update(c, fail, now.Add(time.Hour*6), send)
	if len(sent) != 2 {
		t.Fatal("cooldown")
	}
	st.update(c, nil, now, send)
	if len(sent) != 3 || st.Failures != 0 || st.Notified != 0 || st.LastError != nil {
		t.Fatal(st)
	}
	if _, ok := st.health(20, now); !ok {
		t.Fatal("healthy")
	}
	if msg, ok := st.health(20, now.Add(time.Hour)); ok || !strings.Contains(msg, "STALE") {
		t.Fatal(msg)
	}
	st.LastSuccess = ""
	if _, ok := st.health(20, now); ok {
		t.Fatal("missing timestamp")
	}
	st.update(c, verification, now, send)
	if len(sent) != 4 || sent[3] != riskTitle {
		t.Fatal(sent)
	}
	st.update(c, nil, now, func(string, string) bool { return false })
	if st.State != "HEALTHY" {
		t.Fatal("failed recovery")
	}
	st.update(c, fail, now, send)
	st.update(c, nil, now, send)
	if len(sent) != 4 {
		t.Fatal("unneeded recovery")
	}
}

func TestDuplicateKeys(t *testing.T) {
	a, b := grade{Term: "T", No: "1", Score: "58", ID: "a"}, grade{Term: "T", No: "1", Score: "60", ID: "b"}
	old := map[string]string{"T|1": "60", "T|1|b": "80"}
	got := keys([]grade{b, a}, old)
	if got[0] != "T|1|b" || got[1] != "T|1" {
		t.Fatal("known ID reused legacy key", got)
	}
	got = keys([]grade{a, a, {}}, nil)
	if got[0] != "T|1|a" || got[1] != "T|1|a#2" {
		t.Fatal("repeated ID collision", got)
	}
}
