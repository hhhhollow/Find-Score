package main

import (
	"cmp"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
)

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

var termPattern = regexp.MustCompile(`^(\d{4})-\d{4}-(\d+)`)

func termName(term, user string) string {
	m := termPattern.FindStringSubmatch(term)
	if m == nil {
		return term
	}
	entry, err := strconv.Atoi(user[:min(4, len(user))])
	if err != nil || len(user) < 4 {
		entry = 2024
	}
	year, _ := strconv.Atoi(m[1])
	n := year - entry + 1
	name := fmt.Sprintf("第%d学年", n)
	if n >= 1 && n <= 7 {
		name = "大" + string([]rune("一二三四五六七")[n-1])
	}
	semester := map[string]string{"1": "第一学期", "2": "第二学期", "3": "小学期"}[m[2]]
	return name + cmp.Or(semester, "第"+m[2]+"学期")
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

func (s *session) compare(c config, gs []grade, always bool, send func(string, string) bool) (string, error) {
	if len(gs) == 0 {
		return "", errors.New("成绩接口返回空列表")
	}
	var old map[string]string
	if err := readJSON(cacheFile, &old); err != nil {
		var pathErr *os.PathError
		if errors.As(err, &pathErr) && !os.IsNotExist(err) {
			return "", err
		}
		if !os.IsNotExist(err) {
			log.Print("成绩缓存损坏，将重新建立基线")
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
		s.details(&g)
		line := g.format(c.JWXT.Username, score, ok)
		if ok {
			changed = append(changed, line)
		} else {
			added = append(added, line)
		}
	}
	if old == nil {
		body := fmt.Sprintf("成绩监控已初始化，已缓存 %d 门课程。", len(gs))
		if !send("Find-Score", body) {
			return "", errors.New("Bark 初始化通知失败")
		}
		log.Print(body)
		return "✅ " + body, saveJSON(cacheFile, next)
	}
	avg := average(gs)
	if len(added)+len(changed) == 0 {
		suffix := ""
		if avg != "" {
			suffix = "，总加权 " + avg
		}
		summary := fmt.Sprintf("✅ 查询完成，暂无新成绩（共 %d 门%s）", len(gs), suffix)
		log.Print("没有成绩变化")
		if always && !send("Find-Score 查询完成", summary) {
			log.Print("回执通知发送失败")
			summary += "（⚠️ Bark 推送失败）"
		}
		return summary, nil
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
	body := strings.Join(sections, "\n\n")
	if !send("🎓 成绩提醒", body) {
		return "", errors.New("Bark 通知失败，缓存未更新，下次会重试")
	}
	log.Printf("已发送 %d 条成绩变化", len(added)+len(changed))
	return body, saveJSON(cacheFile, next)
}
