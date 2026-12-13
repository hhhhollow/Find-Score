package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const (
	maxBarkBodyBytes   = 3200
	maxCourseNameBytes = 240
)

type grade struct {
	Term, No, Name, Score, Credit, ID, Usual, Final string
	Items                                           bool
}

func scoresEqual(a, b string) bool {
	if a == b {
		return true
	}
	na, oka := number(a)
	nb, okb := number(b)
	return oka && okb && na == nb
}

func keys(gs []grade, old map[string]string) []string {
	groups := map[string][]int{}
	var order []string
	for i, g := range gs {
		key := strings.TrimSpace(g.Term) + "|" + cmp.Or(strings.TrimSpace(g.No), strings.TrimSpace(g.ID), strings.TrimSpace(g.Name))
		if groups[key] == nil {
			order = append(order, key)
		}
		groups[key] = append(groups[key], i)
	}
	result := make([]string, len(gs))
	used := map[string]bool{}
	for _, base := range order {
		group := groups[base]
		candidates := make([]string, len(group))
		var unmatched []int
		for pos, i := range group {
			id := strings.TrimSpace(gs[i].ID)
			if id != "" {
				if _, known := old[base+"|"+id]; known {
					candidates[pos] = base + "|" + id
					continue
				}
			}
			unmatched = append(unmatched, pos)
		}
		if len(group) == 1 && len(unmatched) == 1 {
			pos := unmatched[0]
			id := strings.TrimSpace(gs[group[pos]].ID)
			_, hasBase := old[base]
			hasSuffixed := false
			if !hasBase && id != "" {
				prefix := base + "|"
				for k := range old {
					if strings.HasPrefix(k, prefix) {
						hasSuffixed = true
						break
					}
				}
			}
			if !hasBase && hasSuffixed && id != "" {
				candidates[pos] = base + "|" + id
			} else {
				candidates[pos] = base
			}
		} else if len(unmatched) > 0 {
			legacyPos := -1
			if score, ok := old[base]; ok {
				for _, pos := range unmatched {
					if scoresEqual(gs[group[pos]].Score, score) {
						legacyPos = pos
						break
					}
				}
				if legacyPos < 0 {
					legacyPos = unmatched[0]
				}
			}
			for _, pos := range unmatched {
				if pos == legacyPos {
					candidates[pos] = base
					continue
				}
				if id := strings.TrimSpace(gs[group[pos]].ID); id != "" {
					candidates[pos] = base + "|" + id
				} else {
					candidates[pos] = base + "#" + strconv.Itoa(pos+1)
				}
			}
		}
		for pos, i := range group {
			candidate := candidates[pos]
			k := candidate
			for n := 2; used[k]; n++ {
				k = fmt.Sprintf("%s#%d", candidate, n)
			}
			result[i] = k
			used[k] = true
		}
	}
	return result
}

func average(gs []grade) string {
	var total, credits float64
	for _, g := range gs {
		score, ok := number(g.Score)
		credit, valid := number(g.Credit)
		if ok && valid && credit > 0 {
			total += score * credit
			credits += credit
		}
	}
	if credits == 0 {
		return ""
	}
	return fmt.Sprintf("%.2f", total/credits)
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

func (g grade) format(user, previous string, updated bool) string {
	lines := []string{truncateUTF8(g.Name, maxCourseNameBytes)}
	if g.Term != "" {
		lines = append(lines, "学期："+truncateUTF8(termName(g.Term, user), 120))
	}
	if g.Usual != "" {
		lines = append(lines, "平时成绩："+truncateUTF8(g.Usual, 120))
	}
	if g.Final != "" {
		lines = append(lines, "期末成绩："+truncateUTF8(g.Final, 120))
	}
	score := truncateUTF8(g.Score, 120)
	if updated {
		score = truncateUTF8(previous, 120) + " → " + score
	}
	lines = append(lines, "总成绩："+score)
	if g.Credit != "" {
		lines = append(lines, "学分："+truncateUTF8(g.Credit, 120))
	}
	return strings.Join(lines, "\n")
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	const ellipsis = "..."
	if maxBytes <= len(ellipsis) {
		return ellipsis[:maxBytes]
	}
	limit := maxBytes - len(ellipsis)
	end := 0
	for i := range s {
		if i > limit {
			break
		}
		end = i
	}
	return s[:end] + ellipsis
}

func fitGradeItem(item string, maxBytes int) string {
	if len(item) <= maxBytes {
		return item
	}
	if first, rest, ok := strings.Cut(item, "\n"); ok {
		if len(rest)+1 < maxBytes {
			return truncateUTF8(first, maxBytes-len(rest)-1) + "\n" + rest
		}
		for _, line := range strings.Split(rest, "\n") {
			if strings.HasPrefix(line, "总成绩：") {
				if len(line)+1 < maxBytes {
					return truncateUTF8(first, maxBytes-len(line)-1) + "\n" + line
				}
				return truncateUTF8(line, maxBytes)
			}
		}
	}
	return truncateUTF8(item, maxBytes)
}

func splitGradeMessages(added, changed []string, avg string, maxBytes int) []notification {
	var sections []string
	if len(added) > 0 {
		sections = append(sections, fmt.Sprintf("🎓 新成绩 %d 门\n\n%s", len(added), strings.Join(added, "\n\n")))
	}
	if len(changed) > 0 {
		sections = append(sections, fmt.Sprintf("🔄 成绩变更 %d 门\n\n%s", len(changed), strings.Join(changed, "\n\n")))
	}
	if avg != "" {
		sections = append(sections, "📊 总加权平均分："+avg)
	}
	full := strings.Join(sections, "\n\n")
	if len(full) <= maxBytes {
		return []notification{{Title: "🎓 成绩提醒", Body: full}}
	}

	var chunks []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			chunks = append(chunks, cur.String())
			cur.Reset()
		}
	}
	appendPiece := func(piece string) {
		piece = truncateUTF8(piece, maxBytes)
		if cur.Len() == 0 {
			cur.WriteString(piece)
			return
		}
		if cur.Len()+2+len(piece) <= maxBytes {
			cur.WriteString("\n\n")
			cur.WriteString(piece)
			return
		}
		flush()
		cur.WriteString(piece)
	}
	appendSection := func(header string, items []string) {
		if len(items) == 0 {
			return
		}
		first := items[0]
		if avail := maxBytes - len(header) - 2; avail > 0 {
			first = fitGradeItem(first, avail)
		}
		appendPiece(header + "\n\n" + first)
		cont := header + "（续）\n\n"
		for _, item := range items[1:] {
			item = fitGradeItem(item, maxBytes)
			if cur.Len() > 0 && cur.Len()+2+len(item) <= maxBytes {
				cur.WriteString("\n\n")
				cur.WriteString(item)
				continue
			}
			flush()
			if len(cont)+len(item) <= maxBytes {
				cur.WriteString(cont)
				cur.WriteString(item)
			} else {
				cur.WriteString(fitGradeItem(item, maxBytes))
			}
		}
	}

	if len(added) > 0 {
		appendSection(fmt.Sprintf("🎓 新成绩 %d 门", len(added)), added)
	}
	if len(changed) > 0 {
		appendSection(fmt.Sprintf("🔄 成绩变更 %d 门", len(changed)), changed)
	}
	if avg != "" {
		appendPiece("📊 总加权平均分：" + avg)
	}
	flush()

	msgs := make([]notification, len(chunks))
	for i, chunk := range chunks {
		title := "🎓 成绩提醒"
		if len(chunks) > 1 {
			title = fmt.Sprintf("🎓 成绩提醒 (%d/%d)", i+1, len(chunks))
		}
		msgs[i] = notification{Title: title, Body: chunk}
	}
	return msgs
}

type pushProgress struct {
	Hash string `json:"hash"`
	Sent int    `json:"sent"`
}

func batchFingerprint(msgs []notification) string {
	h := sha256.New()
	for _, m := range msgs {
		h.Write([]byte(m.Title))
		h.Write([]byte{0})
		h.Write([]byte(m.Body))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *session) compare(ctx context.Context, c config, gs []grade, always bool, send func(context.Context, notification) error) (string, error) {
	if len(gs) == 0 {
		return "", errors.New("成绩接口返回空列表")
	}
	cachePath := s.app.path(cacheFile)
	progressPath := s.app.path(progressFile)
	var old map[string]string
	if err := readJSON(cachePath, &old); err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && !os.IsNotExist(err) {
			return "", err
		}
		if !os.IsNotExist(err) {
			s.app.logf("成绩缓存损坏，将重新建立基线")
		}
		old = nil
	}
	next := map[string]string{}
	maps.Copy(next, old)
	var added, changed []string
	for i, k := range keys(gs, old) {
		g := gs[i]
		score, ok := old[k]
		if old != nil && ok && scoresEqual(score, g.Score) {
			next[k] = score
			continue
		}
		next[k] = g.Score
		if old == nil {
			continue
		}
		if err := s.details(ctx, &g); err != nil {
			return "", err
		}
		line := g.format(c.JWXT.Username, score, ok)
		if ok {
			changed = append(changed, line)
		} else {
			added = append(added, line)
		}
	}
	if old == nil {
		body := fmt.Sprintf("成绩监控已初始化，已缓存 %d 门课程。", len(gs))
		if err := send(ctx, notification{Title: "Find-Score", Body: body}); err != nil {
			return "", fmt.Errorf("Bark 初始化通知失败: %w", err)
		}
		s.app.logf("%s", body)
		_ = os.Remove(progressPath)
		return "✅ " + body, saveJSON(cachePath, next)
	}
	avg := average(gs)
	if len(added)+len(changed) == 0 {
		_ = os.Remove(progressPath)
		suffix := ""
		if avg != "" {
			suffix = "，总加权 " + avg
		}
		summary := fmt.Sprintf("✅ 查询完成，暂无新成绩（共 %d 门%s）", len(gs), suffix)
		s.app.logf("没有成绩变化")
		if always {
			if err := send(ctx, notification{Title: "Find-Score 查询完成", Body: summary}); err != nil {
				s.app.logf("回执通知发送失败: %v", err)
				summary += "（⚠️ Bark 推送失败）"
			}
		}
		return summary, nil
	}
	msgs := splitGradeMessages(added, changed, avg, maxBarkBodyBytes)
	start := 0
	var fp string
	if len(msgs) > 1 {
		fp = batchFingerprint(msgs)
		var prog pushProgress
		if readJSON(progressPath, &prog) == nil && prog.Hash == fp && prog.Sent > 0 && prog.Sent < len(msgs) {
			start = prog.Sent
		}
	}
	bodies := make([]string, 0, len(msgs))
	for i := 0; i < start; i++ {
		bodies = append(bodies, msgs[i].Body)
	}
	for i := start; i < len(msgs); i++ {
		if err := send(ctx, msgs[i]); err != nil {
			return "", fmt.Errorf("Bark 通知失败，缓存未更新，下次会重试: %w", err)
		}
		bodies = append(bodies, msgs[i].Body)
		if len(msgs) > 1 && i+1 < len(msgs) {
			_ = saveJSON(progressPath, pushProgress{Hash: fp, Sent: i + 1})
		}
	}
	s.app.logf("已发送 %d 条成绩变化（%d 条推送）", len(added)+len(changed), len(msgs))
	if err := saveJSON(cachePath, next); err != nil {
		return "", err
	}
	_ = os.Remove(progressPath)
	return strings.Join(bodies, "\n\n"), nil
}
