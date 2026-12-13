package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
)

const maxBarkBodyBytes = 3200

type grade struct {
	Term, No, Name, Score, Credit, ID, Usual, Final string
	Items                                           bool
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
		legacy := -1
		if len(group) == 1 {
			legacy = group[0]
		} else if score, ok := old[base]; ok {
			// Keep the original unsuffixed key for the legacy row, even after reordering.
			for _, i := range group {
				id := strings.TrimSpace(gs[i].ID)
				_, known := old[base+"|"+id]
				if known && id != "" {
					continue
				}
				if gs[i].Score == score {
					legacy = i
					break
				}
				if legacy < 0 {
					legacy = i
				}
			}
			if legacy < 0 {
				legacy = group[0]
			}
		}
		for pos, i := range group {
			candidate := base
			if i != legacy {
				if id := strings.TrimSpace(gs[i].ID); id != "" {
					candidate += "|" + id
				} else {
					candidate += "#" + strconv.Itoa(pos+1)
				}
			}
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
	lines := []string{g.Name}
	if g.Term != "" {
		lines = append(lines, "学期："+termName(g.Term, user))
	}
	if g.Usual != "" {
		lines = append(lines, "平时成绩："+g.Usual)
	}
	if g.Final != "" {
		lines = append(lines, "期末成绩："+g.Final)
	}
	score := g.Score
	if updated {
		score = previous + " → " + score
	}
	lines = append(lines, "总成绩："+score)
	if g.Credit != "" {
		lines = append(lines, "学分："+g.Credit)
	}
	return strings.Join(lines, "\n")
}

func truncateUTF8(s string, maxBytes int) string {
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
		appendPiece(header + "\n\n" + items[0])
		cont := header + "（续）\n\n"
		for _, item := range items[1:] {
			item = truncateUTF8(item, maxBytes)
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
				cur.WriteString(item)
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

func (s *session) compare(ctx context.Context, c config, gs []grade, always bool, send func(context.Context, notification) error) (string, error) {
	if len(gs) == 0 {
		return "", errors.New("成绩接口返回空列表")
	}
	cachePath := s.app.path(cacheFile)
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
		next[k] = g.Score
		score, ok := old[k]
		if old == nil || ok && score == g.Score {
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
		return "✅ " + body, saveJSON(cachePath, next)
	}
	avg := average(gs)
	if len(added)+len(changed) == 0 {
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
	bodies := make([]string, 0, len(msgs))
	for _, msg := range msgs {
		if err := send(ctx, msg); err != nil {
			return "", fmt.Errorf("Bark 通知失败，缓存未更新，下次会重试: %w", err)
		}
		bodies = append(bodies, msg.Body)
	}
	s.app.logf("已发送 %d 条成绩变化（%d 条推送）", len(added)+len(changed), len(msgs))
	return strings.Join(bodies, "\n\n"), saveJSON(cachePath, next)
}
