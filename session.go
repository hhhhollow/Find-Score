package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	sso       = "https://sso.bistu.edu.cn"
	jwHost    = "jwxt.bistu.edu.cn"
	jw        = "https://" + jwHost
	app       = jw + "/jwapp/sys/cjzhcxapp"
	listURL   = app + "/modules/wdcj/cxwdcj.do"
	loginURL  = sso + "/login?service=https%3A%2F%2Fjwxt.bistu.edu.cn%2Fjwapp%2Fsys%2Fyjsrzfwapp%2FbistuLogin%2FcasLogin.do"
	submitURL = sso + "/username-password/login"
)

var (
	expired      = errors.New("教务系统会话已失效")
	verification = errors.New("教务系统触发风控验证，请在浏览器登录后执行 find-score cookie -i")
)

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

type session struct{ *http.Client }

func newSession(cookies []cookie) *session {
	return &session{&http.Client{Jar: newJar(cookies), Timeout: 20 * time.Second, Transport: schoolTransport(), CheckRedirect: noRedirect}}
}
func (s *session) jar() *jar { return s.Jar.(*jar) }

func (s *session) request(raw string, body []byte, follow bool) (*http.Response, []byte, error) {
	method, attempts, kind := "GET", 3, ""
	if body != nil {
		method, attempts, kind = "POST", 2, "application/x-www-form-urlencoded"
		if raw == submitURL {
			attempts, kind = 1, "application/json"
		}
	}
	for redirects := 0; redirects <= 10; redirects++ {
		req, err := http.NewRequest(method, raw, bytes.NewReader(body))
		if err != nil || !trusted(req.URL) {
			return nil, nil, errors.New("已拒绝非 BISTU HTTPS 地址")
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
		req.Header.Set("Referer", jw+"/jwapp/sys/homeapp/home/index.html?contextPath=/jwapp")
		if kind != "" {
			req.Header.Set("Content-Type", kind)
		}
		var resp *http.Response
		var data []byte
		for n := 0; n < attempts; n++ {
			if n > 0 {
				time.Sleep(time.Second)
				if req.GetBody != nil {
					req.Body, _ = req.GetBody()
				}
			}
			resp, err = s.Do(req)
			if err == nil {
				data, err = io.ReadAll(io.LimitReader(resp.Body, 8<<20+1))
				resp.Body.Close()
				if len(data) > 8<<20 {
					return nil, nil, errors.New("教务系统响应过大")
				}
				if err == nil && (resp.StatusCode < 502 || resp.StatusCode > 504) {
					break
				}
			}
		}
		if err != nil {
			// URL errors may include the one-time CAS ticket.
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			return nil, nil, fmt.Errorf("访问 %s 失败 (%T)", req.URL.Hostname(), err)
		}
		if follow && resp.StatusCode >= 300 && resp.StatusCode < 400 {
			target, err := resp.Location()
			if err != nil || !trusted(target) {
				return nil, nil, errors.New("SSO 重定向无效")
			}
			raw = target.String()
			continue
		}
		return resp, data, nil
	}
	return nil, nil, errors.New("SSO 重定向次数过多")
}

type ssoReply struct {
	Code int
	Msg  string
	Data struct {
		FlowKey, Service string
		Captcha, MFA     any
		Encrypt          struct{ PublicKey string }
	}
}

func truth(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}
func (r ssoReply) risk() bool {
	if truth(r.Data.Captcha) || truth(r.Data.MFA) {
		return true
	}
	for _, word := range []string{"验证码", "滑动", "人机", "二次验证", "MFA", "设备"} {
		if strings.Contains(r.Msg, word) {
			return true
		}
	}
	return false
}

func (s *session) consume(target string) error {
	base, _ := url.Parse(sso)
	u, err := base.Parse(target)
	if err != nil || target == "" || !trusted(u) {
		return errors.New("无效的 SSO service 地址")
	}
	r, _, err := s.request(u.String(), nil, true)
	if err != nil {
		return err
	}
	if r.StatusCode/100 != 2 || r.Request.URL.Hostname() != jwHost {
		return errors.New("SSO 未跳转至教务系统")
	}
	r, _, err = s.request(app+"/*default/index.do?THEME=indigo&forceApp=cjzhcxapp", nil, false)
	if err != nil {
		return err
	}
	if r.StatusCode/100 != 2 {
		return errors.New("教务系统会话注册失败")
	}
	return nil
}

func (s *session) login(c config) error {
	if s.jar().value("TGC") != "" {
		keep := slices.DeleteFunc(s.jar().entries, func(c cookie) bool {
			return strings.TrimPrefix(c.Domain, ".") == jwHost
		})
		s.Jar = newJar(keep)
		if r, _, err := s.request(loginURL, nil, false); err == nil && r.StatusCode/100 == 3 {
			if loc, err := r.Location(); err == nil && trusted(loc) && loc.Hostname() == jwHost && loc.Query().Get("ticket") != "" && s.consume(loc.String()) == nil {
				return saveJSON(cookieFile, s.jar().entries)
			}
		}
	}
	s.Jar = newJar(nil)
	r, _, err := s.request(loginURL, nil, false)
	if err != nil {
		return err
	}
	if s.jar().value("COOKIE_INFO") == "" && r.StatusCode/100 == 3 {
		loc, err := r.Location()
		if err != nil {
			return errors.New("SSO 登录跳转无效")
		}
		if _, _, err = s.request(loc.String(), nil, true); err != nil {
			return err
		}
	}
	info, err := url.PathUnescape(s.jar().value("COOKIE_INFO"))
	var handshake, rules, reply ssoReply
	if err != nil || json.Unmarshal([]byte(info), &handshake) != nil {
		return errors.New("SSO 握手失败，缺少有效 COOKIE_INFO")
	}
	if handshake.risk() {
		return verification
	}
	if handshake.Data.FlowKey == "" {
		return errors.New("SSO 未返回 flowKey")
	}
	r, data, err := s.request(sso+"/api/reset/rules", nil, true)
	if err != nil {
		return err
	}
	if r.StatusCode/100 != 2 || json.Unmarshal(data, &rules) != nil || rules.Code != 200 {
		return errors.New("获取 SSO 公钥失败")
	}
	cipher, err := encryptSM2(c.JWXT.Password, rules.Data.Encrypt.PublicKey)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"username": c.JWXT.Username, "password": cipher, "flowKey": handshake.Data.FlowKey})
	r, data, err = s.request(submitURL, body, false)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, &reply) != nil {
		return errors.New("SSO 登录响应无效")
	}
	if r.StatusCode/100 != 2 || reply.Code != 666666 {
		if reply.risk() {
			return verification
		}
		return fmt.Errorf("SSO 登录失败 (code=%d)", reply.Code)
	}
	if err = s.consume(reply.Data.Service); err != nil {
		return err
	}
	return saveJSON(cookieFile, s.jar().entries)
}

type row map[string]any
type apiReply struct {
	Code  string
	Datas struct {
		Cxwdcj  struct{ Rows []row }
		Details *struct{ ItemScores []row }
	}
}

func (s *session) query(raw string, form url.Values) (apiReply, error) {
	var p apiReply
	r, data, err := s.request(raw, []byte(form.Encode()), false)
	if err != nil {
		return p, err
	}
	if r.StatusCode/100 == 3 || r.StatusCode == 401 || r.StatusCode == 403 {
		return p, expired
	}
	if r.StatusCode/100 != 2 {
		return p, fmt.Errorf("教务系统 HTTP %d", r.StatusCode)
	}
	if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json") {
		return p, expired
	}
	if json.Unmarshal(data, &p) != nil || p.Code != "0" {
		return p, errors.New("成绩接口失败或响应无效")
	}
	return p, nil
}

func text(v any) string {
	if v == nil {
		return ""
	}
	if n, ok := v.(float64); ok {
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	return fmt.Sprint(v)
}

func (s *session) pages() ([]grade, error) {
	var grades []grade
	seen := map[string]bool{}
	for page := 1; page <= 100; page++ {
		p, err := s.query(listURL, url.Values{"pageSize": {"200"}, "pageNumber": {strconv.Itoa(page)}})
		if err != nil {
			return nil, err
		}
		rows := p.Datas.Cxwdcj.Rows
		if rows == nil {
			return nil, errors.New("成绩接口缺少 rows")
		}
		var signature [][4]string
		for _, r := range rows {
			if r == nil {
				return nil, errors.New("成绩行无效")
			}
			g := grade{
				Term: text(r["XNXQDM"]), No: text(r["KCH"]), Name: text(r["KCM"]),
				Score: text(r["XSZCJ"]), Credit: text(r["XF"]), ID: text(r["WID"]),
				Items: truth(r["FXCJ"]),
			}
			if g.Name == "" {
				g.Name = "未知课程"
			}
			signature = append(signature, [4]string{g.ID, g.No, g.Term, g.Score})
			grades = append(grades, g)
		}
		if len(rows) < 200 {
			return grades, nil
		}
		key, _ := json.Marshal(signature)
		if seen[string(key)] {
			return nil, errors.New("成绩列表分页返回重复页面")
		}
		seen[string(key)] = true
	}
	return nil, errors.New("成绩列表超过 100 页")
}

func (s *session) details(g *grade) {
	if !g.Items || g.ID == "" {
		return
	}
	p, err := s.query(app+"/api/wdcj/details.do", url.Values{"WID": {g.ID}})
	if err != nil || p.Datas.Details == nil {
		return
	}
	for _, item := range p.Datas.Details.ItemScores {
		switch item["code"] {
		case "PSCJ":
			g.Usual = text(item["value"])
		case "QMCJ":
			g.Final = text(item["value"])
		}
	}
}

func (s *session) fetch(c config) ([]grade, error) {
	raw, err := os.ReadFile(cookieFile)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	cs, _ := parseCookies(string(raw), false)
	s.Jar = newJar(cs)
	if len(cs) > 0 {
		gs, err := s.pages()
		if !errors.Is(err, expired) {
			return gs, err
		}
	}
	if err = s.login(c); err != nil {
		return nil, err
	}
	gs, err := s.pages()
	if errors.Is(err, expired) {
		return nil, fmt.Errorf("重新登录后%w", expired)
	}
	return gs, err
}
