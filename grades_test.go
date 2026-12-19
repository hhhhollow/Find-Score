package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestChanges(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	c := config{}
	c.JWXT.Username = "2024012345"
	s := a.newSession(nil)
	ok := false
	calls := 0
	send := func(_ context.Context, _ notification) error {
		calls++
		if !ok {
			return errors.New("send failed")
		}
		return nil
	}
	ctx := context.Background()
	gs := []grade{{Term: "2025-2026-2", Name: "课程", No: "CS", Score: "55", Credit: "2", ID: "a"}}
	if _, err := s.compare(ctx, c, nil, checkOptions{manual: true}, send); err == nil || calls != 0 {
		t.Fatal("empty response")
	}
	if _, err := s.compare(ctx, c, gs, checkOptions{manual: true}, send); err == nil {
		t.Fatal("failed initialize")
	}
	if _, err := os.Stat(a.path(cacheFile)); !os.IsNotExist(err) {
		t.Fatal("cache written")
	}
	ok = true
	if _, err := s.compare(ctx, c, gs, checkOptions{manual: true}, send); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(a.path(cacheFile))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("permissions")
	}
	gs = append(gs, grade{Term: gs[0].Term, Name: "课程", No: "CS", ID: "b", Score: "75", Credit: "1"})
	gs[0], gs[1] = gs[1], gs[0]
	body, err := s.compare(ctx, c, gs, checkOptions{manual: true}, send)
	if err != nil || !strings.Contains(body, "新成绩 1 门") || !strings.Contains(body, "大二第二学期") || !strings.Contains(body, "总成绩：75") || strings.Contains(body, "55 →") {
		t.Fatal(body, err)
	}
	var old map[string]string
	if err := readJSON(a.path(cacheFile), &old); err != nil || !maps.Equal(old, map[string]string{"2025-2026-2|CS|a": "55", "2025-2026-2|CS|b": "75"}) {
		t.Fatal(old, err)
	}
	gs[0], gs[1] = gs[1], gs[0]
	calls = 0
	if body, err = s.compare(ctx, c, gs, checkOptions{manual: true}, send); err != nil || calls != 0 || !strings.Contains(body, "总加权 61.67") {
		t.Fatal(body, err)
	}
	ok = false
	if body, err = s.compare(ctx, c, gs, checkOptions{manual: true, always: true}, send); err != nil || calls != 1 || !strings.Contains(body, "推送失败") {
		t.Fatal(body, err)
	}
	gs[1].Score = "80"
	if _, err = s.compare(ctx, c, gs, checkOptions{manual: true}, send); err == nil {
		t.Fatal("lost notification")
	}
	var after map[string]string
	if err = readJSON(a.path(cacheFile), &after); err != nil || !maps.Equal(old, after) {
		t.Fatal("cache advanced on failure")
	}
	ok = true
	if body, err = s.compare(ctx, c, gs, checkOptions{manual: true}, send); err != nil || !strings.Contains(body, "75 → 80") {
		t.Fatal(body, err)
	}
	if average([]grade{{Credit: "0", Score: "100"}, {Credit: "1", Score: "通过"}, {Credit: "NaN", Score: "1"}}) != "" {
		t.Fatal("bad weights")
	}
	if err = os.Remove(a.path(cacheFile)); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(a.path(cacheFile), 0700); err != nil {
		t.Fatal(err)
	}
	calls = 0
	if _, err = s.compare(ctx, c, gs, checkOptions{manual: true}, send); err == nil || calls != 0 {
		t.Fatal("read failure reset baseline")
	}
}

func TestSplitGradeMessages(t *testing.T) {
	t.Parallel()
	want := "课程甲\n\n课程乙\n\n📊 总加权 93.00"
	exact := splitGradeMessages([]string{"课程甲"}, []string{"课程乙"}, "总加权 93.00", len(want))
	if len(exact) != 1 || exact[0].Title != "🎓 新成绩 1 门 · 变更 1 门" || exact[0].Body != want {
		t.Fatalf("unexpected notification at exact byte limit: %+v", exact)
	}
	var added []string
	for i := 1; i <= 30; i++ {
		added = append(added, fmt.Sprintf("高等数学与数据结构综合实验课程%d\n学期：大二第二学期\n平时成绩：95\n期末成绩：92\n总成绩：93\n学分：4.0", i))
	}
	msgs := splitGradeMessages(added, nil, "总加权 93.00", 600)
	if len(msgs) < 5 {
		t.Fatalf("expected multiple chunks, got %d", len(msgs))
	}
	combined := ""
	for i, m := range msgs {
		if len(m.Body) > 600 {
			t.Fatalf("chunk %d exceeded limit: %d bytes", i, len(m.Body))
		}
		if !utf8.ValidString(m.Body) {
			t.Fatalf("chunk %d invalid UTF-8", i)
		}
		wantTitle := fmt.Sprintf("🎓 新成绩 30 门 (%d/%d)", i+1, len(msgs))
		if m.Title != wantTitle {
			t.Fatalf("chunk %d title = %q, want %q", i, m.Title, wantTitle)
		}
		combined += "\n" + m.Body
	}
	for i := 1; i <= 30; i++ {
		needle := fmt.Sprintf("课程%d\n", i)
		if !strings.Contains(combined, needle) {
			t.Fatalf("missing course %d", i)
		}
	}
	if !strings.Contains(msgs[len(msgs)-1].Body, "课程30\n") || !strings.HasSuffix(combined, "📊 总加权 93.00") {
		t.Fatal("average must stay with the last course")
	}
	// Truncate UTF-8 never splits multi-byte runes.
	trunc := truncateUTF8("你好世界测试", 10)
	if len(trunc) > 10 || !utf8.ValidString(trunc) || !strings.HasSuffix(trunc, "...") {
		t.Fatalf("bad truncateUTF8: %q (%d)", trunc, len(trunc))
	}
}

func TestTermName(t *testing.T) {
	t.Parallel()
	cases := []struct {
		term, user, want string
	}{
		{"2024-2025-1", "2024012345", "大一第一学期"},
		{"2025-2026-2", "2024012345", "大二第二学期"},
		{"2025-2026-3", "2024012345", "大二小学期"},
		{"2023-2024-1", "2024012345", "2023-2024-1"}, // pre-entry falls back to raw term
		{"2025-2026-1", "S20240123", "2025-2026-1"},  // non-year prefix does not guess 2024
		{"2025-2026-1", "123", "2025-2026-1"},
		{"custom", "2024012345", "custom"},
	}
	for _, tc := range cases {
		if got := termName(tc.term, tc.user); got != tc.want {
			t.Errorf("termName(%q, %q) = %q, want %q", tc.term, tc.user, got, tc.want)
		}
	}
}

func TestAlerts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := config{Threshold: 2, Cooldown: 6}
	var st status
	now := time.Now()
	var sent []notification
	send := func(_ context.Context, msg notification) error {
		sent = append(sent, msg)
		return nil
	}
	fail := errors.New("failed")
	st.update(ctx, c, fail, now, send, nil)
	if len(sent) != 0 || st.Failures != 1 {
		t.Fatal(st)
	}
	st.update(ctx, c, fail, now, send, nil)
	st.update(ctx, c, fail, now.Add(time.Hour), send, nil)
	if len(sent) != 1 || sent[0].Title != alertTitle || !sent[0].Urgent || st.Failures != 3 || st.AlertKind != alertKindError {
		t.Fatal(st, sent)
	}
	if !strings.Contains(sent[0].Body, "连续失败 2 次") || !strings.Contains(sent[0].Body, "find-score check --manual") {
		t.Fatal("missing alert details", sent[0])
	}
	// Escalation from normal error cooldown to risk verification fires immediately!
	st.update(ctx, c, verification, now.Add(2*time.Hour), send, nil)
	if len(sent) != 2 || sent[1].Title != riskTitle || !sent[1].Urgent || st.AlertKind != alertKindRisk {
		t.Fatal("risk escalation suppressed during normal cooldown", st, sent)
	}
	if !strings.Contains(sent[1].Body, "find-score cookie -i") || strings.Contains(sent[1].Body, "check --manual") {
		t.Fatal("risk alert must request verification", sent[1])
	}
	// Subsequent risk error inside cooldown is properly suppressed.
	st.update(ctx, c, verification, now.Add(3*time.Hour), send, nil)
	if len(sent) != 2 {
		t.Fatal("duplicate risk alert inside cooldown", sent)
	}
	// After cooldown elapses, alert fires again.
	st.update(ctx, c, fail, now.Add(8*time.Hour), send, nil)
	if len(sent) != 3 || st.AlertKind != alertKindError {
		t.Fatal("cooldown", len(sent), st)
	}
	st.update(ctx, c, nil, now.Add(9*time.Hour), send, nil)
	if len(sent) != 4 || sent[3].Urgent || st.Failures != 0 || st.Notified != 0 || st.LastError != nil || st.AlertKind != "" {
		t.Fatal(st, sent)
	}
	if _, ok := st.health(20, now.Add(9*time.Hour)); !ok {
		t.Fatal("healthy")
	}
	if msg, ok := st.health(20, now.Add(10*time.Hour)); ok || !strings.Contains(msg, "STALE") {
		t.Fatal(msg)
	}
	st.LastSuccess = ""
	if _, ok := st.health(20, now); ok {
		t.Fatal("missing timestamp")
	}
	st.update(ctx, c, verification, now, send, nil)
	if len(sent) != 5 || sent[4].Title != riskTitle {
		t.Fatal(sent)
	}
	// Failed recovery marks state HEALTHY but preserves PendingRecovery for retry.
	st.update(ctx, c, nil, now, func(context.Context, notification) error { return errors.New("bark down") }, nil)
	if st.State != "HEALTHY" || st.PendingRecovery == "" {
		t.Fatal("failed recovery should stay healthy with pending retry", st)
	}
	// A subsequent healthy check delivers the pending recovery once and clears it.
	st.update(ctx, c, nil, now.Add(time.Minute), send, nil)
	if len(sent) != 6 || sent[5].Urgent || st.PendingRecovery != "" || !strings.Contains(sent[5].Body, now.Format(time.DateTime)) {
		t.Fatal("pending recovery was not retried", st, sent)
	}
	// No duplicate recovery after PendingRecovery is cleared.
	st.update(ctx, c, nil, now.Add(2*time.Minute), send, nil)
	if len(sent) != 6 {
		t.Fatal("duplicate recovery sent", sent)
	}
	// Unalerted single failure after healthy state does not emit a recovery notice.
	st.update(ctx, c, fail, now.Add(3*time.Minute), send, nil)
	st.update(ctx, c, nil, now.Add(4*time.Minute), send, nil)
	if len(sent) != 6 {
		t.Fatal("unneeded recovery", sent)
	}
	// Pending recovery survives a brief unalerted blip and still delivers on recovery.
	st.update(ctx, c, verification, now.Add(5*time.Minute), send, nil)
	st.update(ctx, c, nil, now.Add(6*time.Minute), func(context.Context, notification) error { return errors.New("bark down") }, nil)
	st.update(ctx, c, fail, now.Add(7*time.Minute), send, nil)
	st.update(ctx, c, nil, now.Add(8*time.Minute), send, nil)
	if len(sent) != 8 || sent[7].Urgent || st.PendingRecovery != "" {
		t.Fatal("pending recovery lost across brief unalerted blip", st, sent)
	}
	// A new alerted outage supersedes any stale PendingRecovery so recovery is sent only once for the new outage.
	st.update(ctx, c, verification, now.Add(9*time.Minute), send, nil)
	st.update(ctx, c, nil, now.Add(10*time.Minute), func(context.Context, notification) error { return errors.New("bark down") }, nil)
	newFail := errors.New("new outage")
	st.update(ctx, c, newFail, now.Add(11*time.Minute), send, nil)
	st.update(ctx, c, newFail, now.Add(12*time.Minute), send, nil)
	if st.PendingRecovery != "" {
		t.Fatal("stale pending recovery was not cleared after new alert", st)
	}
	st.update(ctx, c, nil, now.Add(13*time.Minute), send, nil)
	if len(sent) != 11 || !strings.Contains(sent[10].Body, "new outage") || st.PendingRecovery != "" {
		t.Fatal("new outage recovery incorrect", st, sent)
	}
}

func TestCheckCancelDoesNotPolluteStatus(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	if err := saveJSON(a.path(statusFile), status{State: "HEALTHY", LastSuccess: "2026-12-12 10:00:00"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.schoolClient = func(cs []cookie) *session {
		return &session{
			Client: &http.Client{
				Jar:           newJar(cs),
				CheckRedirect: noRedirect,
				Transport: transport(func(r *http.Request) (*http.Response, error) {
					cancel()
					return nil, context.Canceled
				}),
			},
			app: a,
		}
	}
	var c config
	c.Interval = 20
	c.Threshold = 1
	c.Cooldown = 6
	err := a.check(ctx, c, checkOptions{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	st, loadErr := a.loadStatus()
	if loadErr != nil || st.State != "HEALTHY" || st.Failures != 0 {
		t.Fatalf("signal cancellation corrupted status: %+v (%v)", st, loadErr)
	}
}

func TestDuplicateKeys(t *testing.T) {
	t.Parallel()
	a, b := grade{Term: "T", No: "1", Score: "58", ID: "a"}, grade{Term: "T", No: "1", Score: "60", ID: "b"}
	old := map[string]string{"T|1": "60", "T|1|b": "80"}
	got := gradeSlots([]grade{b, a}, old)
	if got[0].before != "T|1|b" || got[1].before != "T|1" || got[1].after != "T|1|a" {
		t.Fatal("known ID reused legacy key", got)
	}
	got = gradeSlots([]grade{a, a, {}}, nil)
	if got[0].after != "T|1|a" || got[1].after != "T|1|a#2" {
		t.Fatal("repeated ID collision", got)
	}
	// Duplicate WIDs alongside a legacy bare key must not clobber each other during migration.
	app, _, _ := newTestApp(t)
	if err := saveJSON(app.path(cacheFile), map[string]string{"T|1": "55", "T|1|a": "80"}); err != nil {
		t.Fatal(err)
	}
	s := app.newSession(nil)
	dup := []grade{{Term: "T", No: "1", ID: "a", Score: "80"}, {Term: "T", No: "1", ID: "a", Score: "55"}}
	send := func(context.Context, notification) error { return nil }
	for range 2 {
		if body, err := s.compare(t.Context(), config{}, dup, checkOptions{manual: true}, send); err != nil || !strings.Contains(body, "暂无新成绩") {
			t.Fatalf("duplicate WID migration clobbered cache: body=%q err=%v", body, err)
		}
	}
	if body, err := s.compare(t.Context(), config{}, dup[1:], checkOptions{manual: true}, send); err != nil || !strings.Contains(body, "暂无新成绩") {
		t.Fatalf("remaining duplicate was compared to the wrong attempt: body=%q err=%v", body, err)
	}
}

func TestDetailsCancelStopsCompare(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	if err := saveJSON(a.path(cacheFile), map[string]string{"2025-2026-1|OLD": "90"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := a.newSession(nil)
	detailCalls := 0
	s.Transport = transport(func(r *http.Request) (*http.Response, error) {
		detailCalls++
		cancel()
		return nil, context.Canceled
	})
	sent := 0
	send := func(context.Context, notification) error {
		sent++
		return nil
	}
	gs := []grade{
		{Term: "2025-2026-2", No: "CS1", Name: "课程1", Score: "95", ID: "1", Items: true},
		{Term: "2025-2026-2", No: "CS2", Name: "课程2", Score: "96", ID: "2", Items: true},
	}
	_, err := s.compare(ctx, config{}, gs, checkOptions{manual: true}, send)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if detailCalls != 1 || sent != 0 {
		t.Fatalf("compare continued after cancel: detailCalls=%d sent=%d", detailCalls, sent)
	}
	var cached map[string]string
	if err := readJSON(a.path(cacheFile), &cached); err != nil || len(cached) != 1 {
		t.Fatalf("cache modified on canceled details: %+v (%v)", cached, err)
	}
}

func TestDuplicateReductionAndNumericEquivalence(t *testing.T) {
	t.Parallel()
	// 1 -> 2 -> 1 reduction must keep WID-bound row instead of collapsing onto legacy key.
	a, _, _ := newTestApp(t)
	s := a.newSession(nil)
	send := func(context.Context, notification) error { return nil }
	one := grade{Term: "T", No: "CS", ID: "A", Score: "55"}
	two := grade{Term: "T", No: "CS", ID: "B", Score: "75"}
	if _, err := s.compare(context.Background(), config{}, []grade{one}, checkOptions{manual: true}, send); err != nil {
		t.Fatal(err)
	}
	if _, err := s.compare(context.Background(), config{}, []grade{one, two}, checkOptions{manual: true}, send); err != nil {
		t.Fatal(err)
	}
	two.Score = "55"
	body, err := s.compare(context.Background(), config{}, []grade{two}, checkOptions{manual: true}, send)
	if err != nil || !strings.Contains(body, "75 → 55") {
		t.Fatalf("dropped duplicate missed change: body=%q err=%v", body, err)
	}
	// When A reappears unchanged, no spurious change is emitted.
	body, err = s.compare(context.Background(), config{}, []grade{one, two}, checkOptions{manual: true}, send)
	if err != nil || !strings.Contains(body, "暂无新成绩") {
		t.Fatalf("reappearing legacy row caused false alert: body=%q err=%v", body, err)
	}

	// 2 -> 1 when both rows originally used WID keys must not flag remaining row as new.
	a2, _, _ := newTestApp(t)
	s2 := a2.newSession(nil)
	pair := []grade{{Term: "T", No: "CS", ID: "A", Score: "55"}, {Term: "T", No: "CS", ID: "B", Score: "75"}}
	if _, err := s2.compare(context.Background(), config{}, pair, checkOptions{manual: true}, send); err != nil {
		t.Fatal(err)
	}
	body, err = s2.compare(context.Background(), config{}, pair[1:], checkOptions{manual: true}, send)
	if err != nil || !strings.Contains(body, "暂无新成绩") {
		t.Fatalf("2->1 flagged existing WID row as new: %q (%v)", body, err)
	}

	// Numeric equivalence (90.0 vs 90) suppresses upgrade noise while preserving text grades.
	if !scoresEqual("90.0", "90") || scoresEqual("90", "91") || scoresEqual("通过", "优秀") {
		t.Fatal("scoresEqual mismatch")
	}
}

func TestLongCourseNamePreservesScoreAndChunkResume(t *testing.T) {
	t.Parallel()
	// Ultra-long course name must be trimmed without dropping the score transition.
	a, _, _ := newTestApp(t)
	if err := saveJSON(a.path(cacheFile), map[string]string{"T|CS": "90"}); err != nil {
		t.Fatal(err)
	}
	var bodies []string
	s := a.newSession(nil)
	gs := []grade{{Term: "T", Name: strings.Repeat("长", 1100), No: "CS", Score: "99"}}
	if _, err := s.compare(context.Background(), config{}, gs, checkOptions{manual: true}, func(_ context.Context, n notification) error {
		bodies = append(bodies, n.Body)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(bodies, ""), "90 → 99") {
		t.Fatalf("score truncated out of notification: %q", bodies)
	}
	// Direct narrow splitGradeMessages budget still preserves the score line via fitGradeItem.
	narrow := splitGradeMessages(nil, []string{strings.Repeat("课", 200) + "\n学期：大二\n平时成绩：90\n期末成绩：99\n总成绩：90 → 99"}, "", 120)
	if !strings.Contains(narrow[0].Body, "总成绩：90 → 99") {
		t.Fatalf("narrow fitGradeItem lost score: %q", narrow[0].Body)
	}
	// Course names containing '|' keep their exact base key across rounds.
	pipeOld := map[string]string{"2025-2026-2|实验A|实验B": "88"}
	if got := gradeSlots([]grade{{Term: "2025-2026-2", Name: "实验A|实验B", Score: "88"}}, pipeOld); got[0].after != "2025-2026-2|实验A|实验B" {
		t.Fatalf("pipe in course name corrupted base key: %v", got)
	}

	// Multi-chunk push resumes from unconfirmed chunk instead of replaying confirmed chunks.
	a2, _, _ := newTestApp(t)
	if err := saveJSON(a2.path(cacheFile), map[string]string{"T|OLD": "90"}); err != nil {
		t.Fatal(err)
	}
	var many []grade
	for i := range 72 {
		many = append(many, grade{Term: "2025-2026-1", Name: fmt.Sprintf("高等数学与实验课程%02d", i), No: fmt.Sprint(i), Score: "80", Credit: "2"})
	}
	s2 := a2.newSession(nil)
	var delivered []notification
	failedOnce := false
	send := func(_ context.Context, n notification) error {
		if len(delivered) == 1 && !failedOnce {
			failedOnce = true
			return errors.New("transient push error")
		}
		delivered = append(delivered, n)
		return nil
	}
	if _, err := s2.compare(context.Background(), config{}, many, checkOptions{manual: true}, send); err == nil || !failedOnce {
		t.Fatal("expected partial failure")
	}
	if _, err := s2.compare(context.Background(), config{}, many, checkOptions{manual: true}, send); err != nil {
		t.Fatal(err)
	}
	if len(delivered) != 2 || delivered[0].Title == delivered[1].Title {
		t.Fatalf("expected exactly 2 distinct chunks delivered, got %d (%+v)", len(delivered), delivered)
	}
	if _, err := os.Stat(a2.path(progressFile)); !os.IsNotExist(err) {
		t.Fatalf("progress file not cleaned up: %v", err)
	}
}

func TestGradeIdentityAcrossPolls(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%t", legacy), func(t *testing.T) {
			a, _, _ := newTestApp(t)
			if legacy {
				if err := saveJSON(a.path(cacheFile), map[string]string{"T|CS": "55"}); err != nil {
					t.Fatal(err)
				}
			}
			s := a.newSession(nil)
			poll := func(gs ...grade) string {
				t.Helper()
				body, err := s.compare(t.Context(), config{}, gs, checkOptions{manual: true}, func(context.Context, notification) error { return nil })
				if err != nil {
					t.Fatal(err)
				}
				return body
			}
			one := grade{Term: "T", No: "CS", ID: "1", Name: "原考", Score: "55"}
			two := grade{Term: "T", No: "CS", ID: "2", Name: "补考", Score: "55"}
			if got := poll(one); legacy && !strings.Contains(got, "暂无新成绩") {
				t.Fatal(got)
			}
			one.Score = "70"
			got := poll(two, one)
			if !strings.Contains(got, "原考\n总成绩：55 → 70（+15 分）\nT") || !strings.Contains(got, "新成绩 1 门 · 变更 1 门\n补考\n总成绩：55") {
				t.Fatalf("mixed up two records: %s", got)
			}
			if got = poll(one); !strings.Contains(got, "暂无新成绩") {
				t.Fatal(got)
			}
			if got = poll(grade{Term: "T", No: "CS", ID: "3", Name: "重修", Score: "70"}); !strings.Contains(got, "新成绩 1 门") {
				t.Fatal(got)
			}
		})
	}
}

func TestProgressDestinationAndOrder(t *testing.T) {
	t.Parallel()
	for _, changeDestination := range []bool{true, false} {
		t.Run(fmt.Sprintf("new-destination=%t", changeDestination), func(t *testing.T) {
			a, _, _ := newTestApp(t)
			if err := saveJSON(a.path(cacheFile), map[string]string{"T|OLD": "90"}); err != nil {
				t.Fatal(err)
			}
			var gs []grade
			for i := range 72 {
				gs = append(gs, grade{Term: "2025-2026-1", Name: fmt.Sprintf("高等数学与实验课程%02d", i), No: fmt.Sprint(i), Score: "80", Credit: "2"})
			}
			c := config{Bark: barkConfig{Server: "https://notify.test", Key: "first"}}
			s := a.newSession(nil)
			calls := 0
			send := func(_ context.Context, n notification) error {
				calls++
				if calls == 2 {
					return errors.New("offline")
				}
				return nil
			}
			if _, err := s.compare(t.Context(), c, gs, checkOptions{manual: true}, send); err == nil || calls != 2 {
				t.Fatal(err, calls)
			}
			if changeDestination {
				c.Bark.Key = "second"
			} else {
				slices.Reverse(gs)
			}
			_, err := s.compare(t.Context(), c, gs, checkOptions{manual: true}, send)
			want := 3
			if changeDestination {
				want = 4
			}
			if err != nil || calls != want {
				t.Fatalf("got %d sends, want %d: %v", calls, want, err)
			}
		})
	}
}

func TestAcknowledgedPushSurvivesCacheWriteFailure(t *testing.T) {
	t.Parallel()
	for _, init := range []bool{false, true} {
		t.Run(fmt.Sprintf("init=%t", init), func(t *testing.T) {
			a, _, _ := newTestApp(t)
			s := a.newSession(nil)
			path := a.path(cacheFile)
			if !init {
				if err := saveJSON(path, map[string]string{"T|CS": "70"}); err != nil {
					t.Fatal(err)
				}
			}
			gs := []grade{{Term: "T", No: "CS", Name: "课程", Score: "80"}}
			calls := 0
			send := func(context.Context, notification) error {
				calls++
				if calls == 1 {
					// Block the atomic rename only after Bark confirms the message.
					if !init {
						if err := os.Rename(path, path+".old"); err != nil {
							t.Fatal(err)
						}
					}
					if err := os.Mkdir(path, 0700); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			}
			if _, err := s.compare(t.Context(), config{}, gs, checkOptions{manual: true}, send); err == nil {
				t.Fatal("cache write should have failed")
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if !init {
				if err := os.Rename(path+".old", path); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.compare(t.Context(), config{}, gs, checkOptions{manual: true}, send); err != nil || calls != 1 {
				t.Fatalf("replayed acknowledged push: calls=%d err=%v", calls, err)
			}
			var cache map[string]string
			if err := readJSON(path, &cache); err != nil || cache["T|CS"] != "80" {
				t.Fatalf("cache not committed: %v %v", cache, err)
			}
			if _, err := os.Stat(a.path(progressFile)); !os.IsNotExist(err) {
				t.Fatal("progress not removed after commit")
			}
		})
	}
}

func TestNotificationCancellation(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"receipt", "recovery", "pending-recovery", "heartbeat"} {
		t.Run(phase, func(t *testing.T) {
			a, stdout, stderr := newTestApp(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := config{Interval: 20, Threshold: 2, Cooldown: 6, Bark: barkConfig{Key: "DUMMY_TOKEN", Server: "https://push.test"}}
			if phase == "heartbeat" {
				c.Heartbeat = "https://heartbeat.test/ping?token=DUMMY_TOKEN"
			}
			st := status{State: "HEALTHY", LastSuccess: "2000-01-01 00:00:00"}
			if phase == "recovery" {
				st.State = "UNHEALTHY"
				st.Notified = 1
			}
			if phase == "pending-recovery" {
				st.PendingRecovery = "教务系统查询已恢复正常。"
			}
			for name, v := range map[string]any{statusFile: st, cookieFile: map[string]string{"_WEU": "fake"}, cacheFile: map[string]string{"T|CS": "90"}} {
				if err := saveJSON(a.path(name), v); err != nil {
					t.Fatal(err)
				}
			}
			a.schoolClient = func(cs []cookie) *session {
				return &session{app: a, Client: &http.Client{Jar: newJar(cs), Transport: transport(func(r *http.Request) (*http.Response, error) {
					return response(r, 200, `{"code":"0","datas":{"cxwdcj":{"rows":[{"KCH":"CS","XSZCJ":"90","XNXQDM":"T"}]}}}`), nil
				})}}
			}
			a.notifyClient = &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				cancel()
				return nil, context.Canceled
			})}
			err := a.check(ctx, c, checkOptions{manual: true, always: phase == "receipt"})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("swallowed cancellation: %v", err)
			}
			log, readErr := os.ReadFile(a.path(logFile))
			if readErr != nil || strings.Contains(fmt.Sprint(err, stdout, stderr, string(log)), "DUMMY_TOKEN") {
				t.Fatal("missing or unsafe log", readErr)
			}
			got, err := a.loadStatus()
			if err != nil {
				t.Fatal(err)
			}
			if phase != "heartbeat" && got != st {
				t.Errorf("overwrote status on cancellation: %+v", got)
			}
			if phase == "heartbeat" && got.State != "HEALTHY" {
				t.Fatal("heartbeat undid completed query")
			}
		})
	}
}

func TestSameCourseWithoutWID(t *testing.T) {
	t.Parallel()
	a, _, _ := newTestApp(t)
	s := a.newSession(nil)
	poll := func(scores ...string) string {
		t.Helper()
		var gs []grade
		for _, score := range scores {
			gs = append(gs, grade{Term: "T", No: "CS", Score: score})
		}
		body, err := s.compare(t.Context(), config{}, gs, checkOptions{manual: true}, func(context.Context, notification) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	poll("55", "75", "75")
	for _, scores := range [][]string{{"75", "55", "75.0"}, {"75"}, {"55", "75", "75"}} {
		if got := poll(scores...); !strings.Contains(got, "暂无新成绩") {
			t.Errorf("spurious change for %v: %s", scores, got)
		}
	}
	if got := poll("75", "60", "75"); !strings.Contains(got, "55 → 60") || !strings.Contains(got, "成绩变更 1 门") {
		t.Error(got)
	}
	if got := poll("88", "60", "75", "75"); !strings.Contains(got, "新成绩 1 门") {
		t.Error(got)
	}
	if got := poll("60", "75", "75", "88"); !strings.Contains(got, "暂无新成绩") {
		t.Error(got)
	}
}

func TestRepeatedCourseReordering(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ids  []string
	}{
		{"duplicate WID", []string{"a", "a"}},
		{"mixed WID", []string{"", "a", ""}},
		{"WIDs supplied later", []string{"", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, _ := newTestApp(t)
			s := a.newSession(nil)
			var gs []grade
			for i, id := range tc.ids {
				gs = append(gs, grade{Term: "T", No: "CS", ID: id, Name: "课程", Score: fmt.Sprint(60 + i*10)})
			}
			sent := 0
			poll := func() string {
				t.Helper()
				body, err := s.compare(t.Context(), config{}, gs, checkOptions{manual: true}, func(context.Context, notification) error {
					sent++
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				return body
			}
			poll()
			if tc.name == "WIDs supplied later" {
				gs[0].ID, gs[1].ID = "a", "b"
			}
			slices.Reverse(gs)
			if body := poll(); sent != 1 {
				t.Fatalf("unchanged rows sent again after reorder: %s", body)
			}
			gs[len(gs)-1].Score = "65"
			if body := poll(); sent != 2 || !strings.Contains(body, "60 → 65") || strings.Count(body, " → ") != 1 {
				t.Fatalf("did not isolate the changed score: %s", body)
			}
			slices.Reverse(gs)
			if body := poll(); sent != 2 {
				t.Fatalf("change repeated on next query: %s", body)
			}
		})
	}
}

func TestGradesAndHealthRefactorRegressions(t *testing.T) {
	t.Parallel()

	// Empty splitGradeMessages returns nil cleanly.
	if msgs := splitGradeMessages(nil, nil, "", maxBarkBodyBytes); len(msgs) != 0 {
		t.Fatalf("expected nil for empty messages, got %+v", msgs)
	}

	// Narrow continuation chunk preserves both continuation header and score transition.
	items := []string{
		strings.Repeat("课", 60) + "\n学期：大二\n总成绩：80 → 90",
		strings.Repeat("程", 60) + "\n学期：大二\n总成绩：85 → 95",
	}
	msgs := splitGradeMessages([]string{"新增课程"}, items, "", 120)
	if len(msgs) != 3 {
		t.Fatalf("expected split chunks, got %d", len(msgs))
	}
	for i, m := range msgs {
		if len(m.Body) > 120 || !utf8.ValidString(m.Body) {
			t.Fatalf("chunk %d invalid: len=%d body=%q", i, len(m.Body), m.Body)
		}
	}
	if msgs[2].Title != "🎓 新成绩 1 门 · 变更 2 门 (3/3)" || !strings.Contains(msgs[2].Body, "总成绩：85 → 95") {
		t.Fatalf("continuation chunk lost header or score: %+v", msgs[2])
	}

	// Clock skew backward beyond maxFutureSkew does not permanently mute alerts.
	now := time.Now()
	c := config{Threshold: 1, Cooldown: 6}
	st := status{State: "UNHEALTHY", Failures: 1, Notified: float64(now.Add(time.Hour).Unix()), AlertKind: alertKindError}
	sent := 0
	send := func(context.Context, notification) error {
		sent++
		return nil
	}
	st.update(t.Context(), c, errors.New("boom"), now, send, nil)
	if sent != 1 {
		t.Fatalf("far-future Notified muted alert indefinitely: sent=%d", sent)
	}
	// Small backward skew within maxFutureSkew still respects cooldown.
	st.Notified = float64(now.Add(2 * time.Minute).Unix())
	st.update(t.Context(), c, errors.New("boom"), now, send, nil)
	if sent != 1 {
		t.Fatalf("small clock jitter bypassed cooldown: sent=%d", sent)
	}

	// Negative consecutive_failures is rejected by loadStatus and recovered by loadStatusForCheck.
	a, _, _ := newTestApp(t)
	if err := atomicWrite(a.path(statusFile), []byte(`{"status":"UNHEALTHY","consecutive_failures":-3}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.loadStatus(); err == nil {
		t.Fatal("loadStatus accepted negative consecutive_failures")
	}
	recovered, err := a.loadStatusForCheck()
	if err != nil || recovered.State != "" || recovered.Failures != 0 {
		t.Fatalf("loadStatusForCheck failed to recover negative failures: %+v (%v)", recovered, err)
	}

	// health() guards interval <= 0 and parses fractional timestamps.
	fresh := status{State: "HEALTHY", LastSuccess: now.UTC().Format(time.RFC3339Nano)}
	if summary, ok := fresh.health(0, now); !ok || !strings.Contains(summary, "HEALTHY") {
		t.Fatalf("health(0) mishandled fresh status: ok=%t summary=%q", ok, summary)
	}
}
