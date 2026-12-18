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
	"slices"
	"strconv"
	"strings"
)

const (
	maxBarkBodyBytes   = 3200
	maxCourseNameBytes = 240
	minContItemBytes   = 40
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

func (g grade) baseKey() string {
	return strings.TrimSpace(g.Term) + "|" + cmp.Or(strings.TrimSpace(g.No), strings.TrimSpace(g.ID), strings.TrimSpace(g.Name))
}

// Without an attempt ID, rows with equal scores are indistinguishable.
// Reserve those matches first, then assign remaining slots deterministically.
func matchUnidentified(gs []grade, group []int, old map[string]string, slots []string, result []string) {
	slices.Sort(slots)
	scoreKey := func(score string) string {
		if n, ok := number(score); ok {
			return strconv.FormatFloat(n, 'g', -1, 64)
		}
		return score
	}
	byScore := make(map[string][]string)
	for _, k := range slots {
		score := scoreKey(old[k])
		byScore[score] = append(byScore[score], k)
	}
	var unmatched []int
	used := make(map[string]bool)
	for _, i := range group {
		score := scoreKey(gs[i].Score)
		if matches := byScore[score]; len(matches) > 0 {
			result[i] = matches[0]
			used[matches[0]] = true
			byScore[score] = matches[1:]
		} else {
			unmatched = append(unmatched, i)
		}
	}
	for _, k := range slots {
		if len(unmatched) > 0 && !used[k] {
			result[unmatched[0]] = k
			unmatched = unmatched[1:]
		}
	}
}

// A WID identifies an attempt even if it is currently the only one. Older
// snapshots used the bare term/course key for the first attempt. Match that
// key at most once, after reserving all known WIDs.
func keys(gs []grade, old map[string]string) []string {
	groups := map[string][]int{}
	var order []string
	for i, g := range gs {
		base := g.baseKey()
		if groups[base] == nil {
			order = append(order, base)
		}
		groups[base] = append(groups[base], i)
	}
	numbered := map[string][]string{}
	for k := range old {
		if i := strings.LastIndexByte(k, '#'); i >= 0 && groups[k[:i]] != nil && groups[k] == nil {
			if n, err := strconv.Atoi(k[i+1:]); err == nil && n > 0 {
				numbered[k[:i]] = append(numbered[k[:i]], k)
			}
		}
	}
	result := make([]string, len(gs))
	used := map[string]bool{}
	for _, base := range order {
		group := groups[base]
		legacyScore, hasLegacy := old[base]
		if slots := numbered[base]; len(slots) > 0 && !slices.ContainsFunc(group, func(i int) bool { return strings.TrimSpace(gs[i].ID) != "" }) {
			if hasLegacy {
				slots = append(slots, base)
			}
			matchUnidentified(gs, group, old, slots, result)
			for _, i := range group {
				if result[i] != "" {
					used[result[i]] = true
				}
			}
		}
		legacy, nextNumber := -1, 1
		for _, i := range group {
			if result[i] != "" {
				continue
			}
			g := gs[i]
			id := strings.TrimSpace(g.ID)
			k := base
			if id != "" && (strings.TrimSpace(g.No) != "" || len(group) > 1) {
				k += "|" + id
			} else if len(group) > 1 {
				for {
					k = base + "#" + strconv.Itoa(nextNumber)
					nextNumber++
					if !used[k] && groups[k] == nil {
						break
					}
				}
			}
			candidate := k
			for n := 2; used[k]; n++ {
				k = fmt.Sprintf("%s#%d", candidate, n)
			}
			result[i] = k
			used[k] = true
			if _, known := old[k]; !known && hasLegacy && !used[base] {
				if legacy < 0 || (!scoresEqual(gs[legacy].Score, legacyScore) && scoresEqual(g.Score, legacyScore)) {
					legacy = i
				}
			}
		}
		if legacy >= 0 && !used[base] {
			result[legacy] = base
			used[base] = true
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
	if len(added) == 0 && len(changed) == 0 && avg == "" {
		return nil
	}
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
		for _, rawItem := range items[1:] {
			item := fitGradeItem(rawItem, maxBytes)
			if cur.Len() > 0 && cur.Len()+2+len(item) <= maxBytes {
				cur.WriteString("\n\n")
				cur.WriteString(item)
				continue
			}
			flush()
			if len(cont)+len(item) <= maxBytes {
				cur.WriteString(cont)
				cur.WriteString(item)
			} else if avail := maxBytes - len(cont); avail >= minContItemBytes {
				cur.WriteString(cont)
				cur.WriteString(fitGradeItem(rawItem, avail))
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

type pushProgress struct {
	Hash string `json:"hash"`
	Sent int    `json:"sent"`
}

func batchFingerprint(c config, msgs []notification) string {
	h := sha256.New()
	// A different recipient has not received any part of this batch.
	for _, field := range []string{c.JWXT.Username, c.Bark.Server, c.Bark.Key} {
		h.Write([]byte(field))
		h.Write([]byte{0})
	}
	for _, m := range msgs {
		h.Write([]byte(m.Title))
		h.Write([]byte{0})
		h.Write([]byte(m.Body))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *session) loadGradeCache(cachePath string) (map[string]string, error) {
	var old map[string]string
	if err := readJSON(cachePath, &old); err != nil {
		if isPathError(err) {
			return nil, err
		}
		if !errors.Is(err, os.ErrNotExist) {
			s.app.logf("成绩缓存损坏，将重新建立基线")
		}
		return nil, nil
	}
	return old, nil
}

func (s *session) sendGradeBatches(ctx context.Context, c config, progressPath string, msgs []notification, send func(context.Context, notification) error) ([]string, error) {
	start := 0
	var fp string
	if len(msgs) > 1 {
		fp = batchFingerprint(c, msgs)
		var prog pushProgress
		if readJSON(progressPath, &prog) == nil && prog.Hash == fp && prog.Sent > 0 && prog.Sent <= len(msgs) {
			start = prog.Sent
		}
	}
	bodies := make([]string, 0, len(msgs))
	for i := 0; i < start; i++ {
		bodies = append(bodies, msgs[i].Body)
	}
	for i := start; i < len(msgs); i++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := send(ctx, msgs[i]); err != nil {
			return nil, fmt.Errorf("Bark 通知失败，缓存未更新，下次会重试: %w", err)
		}
		bodies = append(bodies, msgs[i].Body)
		if len(msgs) > 1 {
			if err := saveJSON(progressPath, pushProgress{Hash: fp, Sent: i + 1}); err != nil {
				s.app.logf("保存推送进度失败，重试时可能重复通知: %v", err)
			}
		}
	}
	return bodies, nil
}

func (s *session) compare(ctx context.Context, c config, gs []grade, always bool, send func(context.Context, notification) error) (string, error) {
	if len(gs) == 0 {
		return "", errors.New("成绩接口返回空列表")
	}
	cachePath := s.app.path(cacheFile)
	progressPath := s.app.path(progressFile)
	old, err := s.loadGradeCache(cachePath)
	if err != nil {
		return "", err
	}
	next := map[string]string{}
	maps.Copy(next, old)
	var added, changed []string
	migrated := false
	assigned := keys(gs, old)
	taken := make(map[string]bool, len(assigned))
	for _, k := range assigned {
		taken[k] = true
	}
	for i, k := range assigned {
		g := gs[i]
		score, ok := old[k]
		if id := strings.TrimSpace(g.ID); ok && id != "" && strings.TrimSpace(g.No) != "" && k == g.baseKey() {
			target := k + "|" + id
			if _, exists := next[target]; !exists && !taken[target] {
				delete(next, k)
				k = target
				taken[target] = true
				migrated = true
			}
		}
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
		if migrated {
			if err := saveJSON(cachePath, next); err != nil {
				return "", err
			}
		}
		_ = os.Remove(progressPath)
		suffix := ""
		if avg != "" {
			suffix = "，总加权 " + avg
		}
		summary := fmt.Sprintf("✅ 查询完成，暂无新成绩（共 %d 门%s）", len(gs), suffix)
		s.app.logf("没有成绩变化")
		if always {
			if err := send(ctx, notification{Title: "Find-Score 查询完成", Body: summary}); err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				s.app.logf("回执通知发送失败: %v", err)
				summary += "（⚠️ Bark 推送失败）"
			}
		}
		return summary, nil
	}
	// API row order may change between retries. Keep chunk boundaries stable.
	slices.Sort(added)
	slices.Sort(changed)
	msgs := splitGradeMessages(added, changed, avg, maxBarkBodyBytes)
	bodies, err := s.sendGradeBatches(ctx, c, progressPath, msgs, send)
	if err != nil {
		return "", err
	}
	s.app.logf("已发送 %d 条成绩变化（%d 条推送）", len(added)+len(changed), len(msgs))
	if err := saveJSON(cachePath, next); err != nil {
		return "", err
	}
	_ = os.Remove(progressPath)
	return strings.Join(bodies, "\n\n"), nil
}
