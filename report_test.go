package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestHealthMessagesAndPendingRecovery(t *testing.T) {
	t.Parallel()
	a, out, _ := newTestApp(t)
	now := time.Now().Truncate(time.Second)
	st := status{State: "HEALTHY", LastSuccess: now.Add(-time.Hour).Format(time.DateTime)}
	var sent []notification
	send := func(_ context.Context, msg notification) error {
		sent = append(sent, msg)
		if len(sent) == 2 {
			return errors.New("offline")
		}
		return nil
	}
	c := config{Threshold: 1, Cooldown: 6}
	err := &os.LinkError{Op: "rename", Old: "/Users/PRIVATE/grades.json", New: "/Users/PRIVATE/scores.json", Err: os.ErrPermission}
	st.update(t.Context(), c, err, now, send, nil)
	if len(sent) != 1 || !strings.Contains(sent[0].Body, st.LastSuccess) || strings.Contains(sent[0].Body, "PRIVATE") {
		t.Fatalf("unexpected alert %v", sent)
	}
	st.update(t.Context(), c, nil, now, send, nil)
	if err := saveJSON(a.path(statusFile), st); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.printHealthFor(20, ""); err != nil || !ok || !strings.Contains(out.String(), "待补发") {
		t.Fatalf("missing pending recovery in healthy status: %v %s", err, out)
	}
	st.update(t.Context(), c, nil, now.Add(20*time.Minute), send, nil)
	if len(sent) != 3 || sent[1] != sent[2] || st.PendingRecovery != "" || strings.Contains(sent[2].Body, "PRIVATE") {
		t.Fatalf("recovery changed on retry: %v", sent)
	}
}

func TestPreviewIsLocal(t *testing.T) {
	t.Parallel()
	a, stdout, _ := newTestApp(t)
	a.notifyClient = nil
	a.schoolClient = func([]cookie) *session {
		t.Fatal("offline preview started a session")
		return nil
	}
	got := runOut(t, a, stdout, "preview")
	for _, want := range []string{"示例数据", "数据结构", "84 → 88.5（+4.5 分）", "学期加权 90.60", "总加权 88.11", "暂无新成绩"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in preview:\n%s", want, got)
		}
	}
	if files, err := os.ReadDir(a.dir); err != nil || len(files) != 0 {
		t.Fatalf("preview touched runtime directory: %v %v", files, err)
	}
}

func TestGradeMessageDetails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ before, after, line string }{
		{"", "合格", "总成绩：合格"},
		{"通过", "优秀", "总成绩：通过 → 优秀"},
		{"88", "优秀", "总成绩：88 → 优秀"},
		{"92", "90.75", "总成绩：92 → 90.75（-1.25 分）"},
		{"80.1", "80.2", "总成绩：80.1 → 80.2（+0.1 分）"},
		{"80", "80.005", "总成绩：80 → 80.005（+0.01 分）"},
		{"80", "80.001", "总成绩：80 → 80.001"},
	} {
		g := grade{Term: "2025-2026-2", Name: "人工\n智能", Credit: "2", Score: tc.after, Final: "89"}
		changes := []gradeChange{{g, tc.before}}
		msgs := gradeMessages("20240000", []grade{g}, changes)
		want := "人工 智能\n" + tc.line + "\n大二第二学期 · 2 学分\n期末 89"
		if len(msgs) != 1 || !strings.HasPrefix(msgs[0].Body, want) || strings.Contains(msgs[0].Body, "学期加权") {
			t.Errorf("bad notification: %+v, want %q", msgs, want)
		}
	}
	gs := []grade{{Term: "A", Name: "课程甲", Score: "85", Credit: "2"}, {Term: "B", Name: "课程乙", Score: "95", Credit: "3"}}
	msgs := gradeMessages("", gs, []gradeChange{{grade: gs[0]}, {gs[1], "90"}})
	if body := msgs[0].Body; strings.Contains(body, "学期加权") || !strings.HasSuffix(body, "总加权 91.00") {
		t.Fatalf("mixed semesters reported an ambiguous average: %s", body)
	}
}

func TestDecimalAverageStableAcrossRetries(t *testing.T) {
	t.Parallel()
	gs := []grade{
		{Score: "60.2", Credit: "1.5"},
		{Score: "80.3", Credit: "2"},
		{Score: "75.5", Credit: "2.5"},
	}
	for range 2 {
		if got := average(gs); got != "73.28" {
			t.Errorf("weighted score 73.275 rounded to %q", got)
		}
		slices.Reverse(gs)
	}
}

func TestCheckListLocalOnly(t *testing.T) {
	t.Parallel()
	a, stdout, _ := newTestApp(t)
	const user = "20240000"
	for name, raw := range map[string]string{
		configFile: `{"jwxt":{"username":"20240000","password":"secret"},"bark":{"key":"dummy"}}`,
		cookieFile: `{"_WEU":"fake"}`,
		cacheFile:  `{"2024-2025-1|A":"80","2025-2026-2|B":"92","2025-2026-2|C":"通过"}`,
	} {
		if err := atomicWrite(a.path(name), []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.setAccountOwner(accountID(user)); err != nil {
		t.Fatal(err)
	}
	queries, pushes := 0, 0
	a.schoolClient = func(cs []cookie) *session {
		return &session{app: a, Client: &http.Client{Jar: newJar(cs), Transport: transport(func(r *http.Request) (*http.Response, error) {
			queries++
			if r.URL.String() != listURL {
				t.Fatalf("unexpected request %s", r.URL.Path)
			}
			return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[
				{"KCH":"A","XNXQDM":"2024-2025-1","KCM":"代数","XSZCJ":"80","XF":2},
				{"KCH":"C","XNXQDM":"2025-2026-2","KCM":"体育","XSZCJ":"通过","XF":1},
				{"KCH":"B","XNXQDM":"2025-2026-2","KCM":"数据结构","XSZCJ":"92","XF":3,"FXCJ":true}
			]}}}`), nil
		})}}
	}
	var receipt notification
	a.notifyClient = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		pushes++
		if err := json.NewDecoder(r.Body).Decode(&receipt); err != nil {
			t.Fatal(err)
		}
		return response(r, 200, `{"code":200}`), nil
	})}
	first := runOut(t, a, stdout, "check", "--list")
	if queries != 1 || pushes != 0 {
		t.Fatalf("list made extra requests: queries=%d pushes=%d", queries, pushes)
	}
	second := runOut(t, a, stdout, "check", "--list", "--notify-always")
	if queries != 2 || pushes != 1 || first != second || !strings.Contains(receipt.Body, "总加权 87.20") {
		t.Fatalf("unexpected receipt or output: %v %v %v %v", queries, pushes, receipt, second)
	}
	for _, want := range []string{"大二第二学期 · 2 门 · 加权 92.00", "通过  体育", "92  数据结构", "大一第一学期 · 1 门 · 加权 80.00"} {
		if !strings.Contains(first, want) {
			t.Errorf("missing %q in list:\n%s", want, first)
		}
	}
	if strings.Index(first, "大二") > strings.Index(first, "大一") || strings.Contains(first, user) {
		t.Fatalf("list order or privacy: %s", first)
	}
	log, err := os.ReadFile(a.path(logFile))
	if err != nil || strings.Contains(fmt.Sprint(receipt, string(log)), "数据结构") {
		t.Fatalf("local course list leaked to receipt or log: %v %v", receipt, err)
	}
}
