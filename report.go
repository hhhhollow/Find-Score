package main

import (
	"cmp"
	"fmt"
	"io"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxBarkBodyBytes = 3200

// Round only for display. Floating-point summation can otherwise change
// the notification (and its retry fingerprint) when the API reorders rows.
func decimal(raw string) (*big.Rat, bool) {
	if _, ok := number(raw); !ok {
		return nil, false
	}
	return new(big.Rat).SetString(strings.TrimSpace(raw))
}

func average(gs []grade) string {
	var total, credits big.Rat
	for _, g := range gs {
		score, ok := decimal(g.Score)
		credit, valid := decimal(g.Credit)
		if ok && valid && credit.Sign() > 0 {
			total.Add(&total, score.Mul(score, credit))
			credits.Add(&credits, credit)
		}
	}
	if credits.Sign() == 0 {
		return ""
	}
	return total.Quo(&total, &credits).FloatString(2)
}

var (
	termPattern   = regexp.MustCompile(`^(\d{4})-\d{4}-(\d+)`)
	gradeNumbers  = []rune("一二三四五六七")
	semesterNames = map[string]string{"1": "第一学期", "2": "第二学期", "3": "小学期"}
)

func termName(term, user string) string {
	m := termPattern.FindStringSubmatch(term)
	if m == nil || len(user) < 4 {
		return term
	}
	entry, err := strconv.Atoi(user[:4])
	if err != nil || entry < 1990 || entry > 2100 {
		return term
	}
	year, _ := strconv.Atoi(m[1])
	n := year - entry + 1
	if n < 1 {
		return term
	}
	name := fmt.Sprintf("第%d学年", n)
	if n <= len(gradeNumbers) {
		name = "大" + string(gradeNumbers[n-1])
	}
	return name + cmp.Or(semesterNames[m[2]], "第"+m[2]+"学期")
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:max(0, maxBytes)]
	}
	end := maxBytes - len(ellipsis)
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end] + ellipsis
}

func inline(s string, limit int) string {
	return truncateUTF8(strings.Join(strings.Fields(s), " "), limit)
}

func (change gradeChange) scoreLine() string {
	score := inline(change.Score, 120)
	if change.previous == "" {
		return "总成绩：" + score
	}
	line := "总成绩：" + inline(change.previous, 120) + " → " + score
	before, wasNumeric := decimal(change.previous)
	after, isNumeric := decimal(change.Score)
	if !wasNumeric || !isNumeric {
		return line
	}
	delta := after.Sub(after, before).FloatString(2)
	if delta == "0.00" || delta == "-0.00" {
		return line
	}
	if !strings.HasPrefix(delta, "-") {
		delta = "+" + delta
	}
	return line + "（" + strings.TrimSuffix(strings.TrimRight(delta, "0"), ".") + " 分）"
}

func joinFields(separator string, fields ...string) string {
	return strings.Join(slices.DeleteFunc(fields, func(s string) bool { return s == "" }), separator)
}

func labeled(format, value string) string {
	if value == "" {
		return ""
	}
	return fmt.Sprintf(format, inline(value, 120))
}

func (c gradeChange) format(user string) string {
	meta := joinFields(" · ", inline(termName(c.Term, user), 120), labeled("%s 学分", c.Credit))
	details := joinFields(" · ", labeled("平时 %s", c.Usual), labeled("期末 %s", c.Final))
	return joinFields("\n", inline(c.Name, 240), c.scoreLine(), meta, details)
}

func gradeMessages(user string, gs []grade, changes []gradeChange) []notification {
	var added, changed []string
	term := changes[0].Term
	for _, change := range changes {
		line := change.format(user)
		if change.previous == "" {
			added = append(added, line)
		} else {
			changed = append(changed, line)
		}
		if change.Term != term {
			term = ""
		}
	}
	// Keep chunk boundaries stable when the API reorders the same records.
	slices.Sort(added)
	slices.Sort(changed)
	var semester string
	if term != "" {
		if courses := byTerm(gs)[term]; len(courses) < len(gs) {
			semester = labeled("学期加权 %s", average(courses))
		}
	}
	stats := joinFields(" · ", semester, labeled("总加权 %s", average(gs)))
	return splitGradeMessages(added, changed, stats, maxBarkBodyBytes)
}

func fitGradeItem(item string, limit int) string {
	if len(item) <= limit {
		return item
	}
	name, rest, _ := strings.Cut(item, "\n")
	for line := range strings.SplitSeq(rest, "\n") {
		if strings.HasPrefix(line, "总成绩：") {
			if len(line)+1 >= limit {
				return truncateUTF8(line, limit)
			}
			return truncateUTF8(name, limit-len(line)-1) + "\n" + line
		}
	}
	return truncateUTF8(item, limit)
}

func splitGradeMessages(added, changed []string, stats string, limit int) []notification {
	items := slices.Concat(added, changed)
	if len(items) == 0 {
		return nil
	}
	title := fmt.Sprintf("🎓 新成绩 %d 门", len(added))
	switch {
	case len(added) == 0:
		title = fmt.Sprintf("🔄 成绩变更 %d 门", len(changed))
	case len(changed) > 0:
		title += fmt.Sprintf(" · 变更 %d 门", len(changed))
	}
	// Keep the summary with the final course, never send it by itself.
	if stats != "" {
		items[len(items)-1] += "\n\n📊 " + stats
	}

	var msgs []notification
	for len(items) > 0 {
		n, size := 1, len(items[0])
		for n < len(items) && size+2+len(items[n]) <= limit {
			size += 2 + len(items[n])
			n++
		}
		body := fitGradeItem(strings.Join(items[:n], "\n\n"), limit)
		msgs = append(msgs, notification{Title: title, Body: body})
		items = items[n:]
	}
	if len(msgs) > 1 {
		for i := range msgs {
			msgs[i].Title = fmt.Sprintf("%s (%d/%d)", title, i+1, len(msgs))
		}
	}
	return msgs
}

func gradeCount(gs []grade) string {
	return joinFields(" · ", fmt.Sprintf("共 %d 门课程", len(gs)), labeled("总加权 %s", average(gs)))
}

func initMessage(gs []grade) notification {
	return notification{Title: "✅ 成绩监控已初始化", Body: gradeCount(gs) + "\n有新成绩或改分时会自动提醒。"}
}

func receiptMessage(gs []grade) notification {
	return notification{Title: "✅ 暂无新成绩或变更", Body: gradeCount(gs)}
}

func (n notification) text() string {
	return n.Title + "\n" + n.Body
}

func messageText(msgs []notification, separator string) string {
	parts := make([]string, len(msgs))
	for i, msg := range msgs {
		parts[i] = msg.text()
	}
	return strings.Join(parts, separator)
}

func byTerm(gs []grade) map[string][]grade {
	terms := make(map[string][]grade)
	for _, g := range gs {
		terms[g.Term] = append(terms[g.Term], g)
	}
	return terms
}

func gradeList(user string, gs []grade) string {
	terms := byTerm(gs)
	var out strings.Builder
	for _, term := range slices.Backward(slices.Sorted(maps.Keys(terms))) {
		courses := terms[term]
		slices.SortFunc(courses, compareCourses)
		name := cmp.Or(inline(termName(term, user), 120), "未标注学期")
		fmt.Fprintln(&out)
		fmt.Fprintln(&out, joinFields(" · ", name, fmt.Sprintf("%d 门", len(courses)), labeled("加权 %s", average(courses))))
		for _, g := range courses {
			course := joinFields(" · ", inline(g.Name, 240), labeled("%s 学分", g.Credit))
			fmt.Fprintf(&out, "  %s  %s\n", inline(g.Score, 120), course)
		}
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// Render the actual notification templates without loading a user's data.
func previewNotifications(w io.Writer) error {
	const user = "20240000"
	gs := []grade{
		{Term: "2025-2026-2", Name: "数据结构", Score: "92", Credit: "3", Usual: "96", Final: "90"},
		{Term: "2025-2026-2", Name: "大学英语", Score: "88.5", Credit: "2"},
		{Term: "2025-2026-1", Name: "高等数学", Score: "85", Credit: "4"},
	}
	changes := []gradeChange{{grade: gs[0]}, {grade: gs[1], previous: "84"}}
	msgs := []notification{initMessage(gs)}
	msgs = append(msgs, gradeMessages(user, gs, changes)...)
	reason := "访问教务系统超时"
	st := status{Failures: 2, LastSuccess: "2026-06-18 09:00:00", LastError: &reason}
	msgs = append(msgs, receiptMessage(gs), st.alert(alertKindError),
		notification{Title: recoveryTitle, Body: st.recoveryBody("2026-06-18 10:00:00")})
	_, err := fmt.Fprintln(w, "Find-Score 通知预览 · 示例数据，不会推送\n\n"+messageText(msgs, "\n\n────────────\n"))
	return err
}
