package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

const (
	gradePageSize = 200
	maxGradePages = 100
)

// The API alternates between JSON numbers and strings. In particular, a
// numeric WID must never pass through float64.
type apiText string

func (t *apiText) UnmarshalJSON(raw []byte) error {
	if raw[0] == '"' {
		var s string
		err := json.Unmarshal(raw, &s)
		*t = apiText(strings.TrimSpace(s))
		return err
	}
	var n json.Number
	err := json.Unmarshal(raw, &n)
	*t = apiText(n)
	return err
}

type gradeRow struct {
	XH, XNXQDM, KCH, KCM, XSZCJ, XF, WID apiText
	FXCJ                                 any
}

type apiReply struct {
	Code  apiText
	Datas struct {
		Cxwdcj  struct{ Rows []gradeRow }
		Details *struct {
			ItemScores []struct {
				Code  string
				Value json.RawMessage
			}
		}
	}
}

func (s *session) query(ctx context.Context, raw string, form url.Values) (apiReply, error) {
	var p apiReply
	r, data, err := s.request(ctx, raw, []byte(form.Encode()))
	if err != nil {
		return p, err
	}
	switch {
	case r.StatusCode/100 == 3 || r.StatusCode == http.StatusUnauthorized || r.StatusCode == http.StatusForbidden:
		return p, expired
	case r.StatusCode/100 != 2:
		return p, fmt.Errorf("教务系统 HTTP %d", r.StatusCode)
	case !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json"):
		return p, expired
	case json.Unmarshal(data, &p) != nil || p.Code != "0":
		return p, errors.New("成绩接口失败或响应无效")
	}
	return p, nil
}

func (s *session) gradePage(ctx context.Context, expected string, size, page int) ([]grade, string, error) {
	p, err := s.query(ctx, listURL, url.Values{"pageSize": {strconv.Itoa(size)}, "pageNumber": {strconv.Itoa(page)}})
	if err != nil {
		return nil, "", err
	}
	rows := p.Datas.Cxwdcj.Rows
	if rows == nil {
		return nil, "", errors.New("成绩接口缺少 rows")
	}
	var user string
	gs := make([]grade, 0, len(rows))
	for _, r := range rows {
		if r.XH != "" {
			user = string(r.XH)
			if expected != "" && user != expected {
				return nil, "", accountMismatch
			}
		}
		if r.XSZCJ == "" {
			return nil, "", errors.New("成绩行缺少有效成绩")
		}
		if r.KCH == "" && r.WID == "" && r.KCM == "" {
			return nil, "", errors.New("成绩行缺少课程标识")
		}
		if r.KCM == "" {
			r.KCM = "未知课程"
		}
		gs = append(gs, grade{
			Term: string(r.XNXQDM), No: string(r.KCH), Name: string(r.KCM),
			Score: string(r.XSZCJ), Credit: string(r.XF), ID: string(r.WID), Items: truth(r.FXCJ),
		})
	}
	return gs, user, nil
}

// A valid session can have no grades. Only an explicit XH identifies legacy data.
func (s *session) probeUser(ctx context.Context, expectedUser string) (string, error) {
	_, user, err := s.gradePage(ctx, expectedUser, 1, 1)
	return user, err
}

func (s *session) pages(ctx context.Context, expectedUser string) ([]grade, error) {
	var grades []grade
	seen := map[[sha256.Size]byte]bool{}
	for page := 1; page <= maxGradePages; page++ {
		rows, _, err := s.gradePage(ctx, expectedUser, gradePageSize, page)
		if err != nil {
			return nil, err
		}
		if len(rows) < gradePageSize {
			return append(grades, rows...), nil
		}
		// A server ignoring pageNumber may reorder the rows on each request.
		slices.SortFunc(rows, compareCourses)
		data, _ := json.Marshal(rows)
		key := sha256.Sum256(data)
		if seen[key] {
			return nil, errors.New("成绩列表分页返回重复页面")
		}
		seen[key] = true
		grades = append(grades, rows...)
	}
	return nil, fmt.Errorf("成绩列表超过 %d 页", maxGradePages)
}

func (s *session) details(ctx context.Context, g *grade) error {
	if !g.Items || g.ID == "" {
		return nil
	}
	p, err := s.query(ctx, appURL+"/api/wdcj/details.do", url.Values{"WID": {g.ID}})
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.app.logf("获取课程明细失败: %v", err)
		return nil
	}
	s.persistRefreshedCookies()
	if p.Datas.Details == nil {
		s.app.logf("课程明细响应缺少 details 字段")
		return nil
	}
	for _, item := range p.Datas.Details.ItemScores {
		var val apiText
		if json.Unmarshal(item.Value, &val) != nil {
			continue
		}
		switch item.Code {
		case "PSCJ":
			g.Usual = string(val)
		case "QMCJ":
			g.Final = string(val)
		}
	}
	return nil
}
