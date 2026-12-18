package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	sso                = "https://sso.bistu.edu.cn"
	jwHost             = "jwxt.bistu.edu.cn"
	jw                 = "https://" + jwHost
	appURL             = jw + "/jwapp/sys/cjzhcxapp"
	listURL            = appURL + "/modules/wdcj/cxwdcj.do"
	loginURL           = sso + "/login?service=https%3A%2F%2Fjwxt.bistu.edu.cn%2Fjwapp%2Fsys%2Fyjsrzfwapp%2FbistuLogin%2FcasLogin.do"
	submitURL          = sso + "/username-password/login"
	schoolTimeout      = 20 * time.Second
	maxSchoolBodyBytes = 8 << 20
	maxRedirects       = 10
	gradePageSize      = 200
	maxGradePages      = 100
)

var (
	expired         = errors.New("教务系统会话已失效")
	accountMismatch = errors.New("当前会话学号与配置不匹配")
	verification    = errors.New("教务系统触发风控验证，请在浏览器登录后执行 find-score cookie -i")
	errTLSVerify    = errors.New("TLS 证书校验失败")
)

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func isRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func isPermanentTLSErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errTLSVerify) {
		return true
	}
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var sysErr x509.SystemRootsError
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &hostErr) || errors.As(err, &sysErr) || errors.As(err, &verifyErr) {
		return true
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return err != nil && strings.HasPrefix(err.Error(), "x509: ")
}

func safeNetErr(err error) string {
	if err == nil {
		return ""
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "请求超时"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.Timeout() {
			return "DNS 解析超时"
		}
		if dnsErr.IsNotFound {
			return "DNS 解析失败（域名不存在）"
		}
		return "DNS 解析失败"
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "请求超时"
	}
	if isPermanentTLSErr(err) {
		return errTLSVerify.Error()
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "连接被对端关闭"
	}
	var sysErrno syscall.Errno
	if errors.As(err, &sysErrno) {
		return sysErrno.Error()
	}
	var unixErrno unix.Errno
	if errors.As(err, &unixErrno) {
		return unixErrno.Error()
	}
	return fmt.Sprintf("%T", err)
}

type session struct {
	*http.Client
	app *app
}

func (a *app) newSession(cookies []cookie) *session {
	if a != nil && a.schoolClient != nil {
		return a.schoolClient(cookies)
	}
	caPath := ""
	if a != nil {
		caPath = a.path(caFile)
	}
	return &session{
		Client: &http.Client{
			Jar:           newJar(cookies),
			Timeout:       schoolTimeout,
			Transport:     schoolTransport(caPath),
			CheckRedirect: noRedirect,
		},
		app: a,
	}
}

func (s *session) jar() *jar { return s.Jar.(*jar) }

func (s *session) request(ctx context.Context, raw string, body []byte, follow bool) (*http.Response, []byte, error) {
	method, attempts, kind := http.MethodGet, 3, ""
	if body != nil {
		method, attempts, kind = http.MethodPost, 2, "application/x-www-form-urlencoded"
		if raw == submitURL {
			attempts, kind = 1, "application/json"
		}
	}
	for redirects := 0; redirects <= maxRedirects; redirects++ {
		u, err := url.Parse(raw)
		if err != nil || !trusted(u) {
			return nil, nil, errors.New("已拒绝非 BISTU HTTPS 地址")
		}
		var resp *http.Response
		var data []byte
		for n := range attempts {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			if n > 0 {
				if sleepErr := sleepCtx(ctx, time.Second<<(n-1)); sleepErr != nil {
					return nil, nil, sleepErr
				}
			}
			var bodyReader io.Reader
			if body != nil {
				bodyReader = bytes.NewReader(body)
			}
			// Build a fresh request per attempt so http.Client.Do does not duplicate Cookie headers on retries.
			req, reqErr := http.NewRequestWithContext(ctx, method, raw, bodyReader)
			if reqErr != nil || !trusted(req.URL) {
				return nil, nil, errors.New("已拒绝非 BISTU HTTPS 地址")
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
			req.Header.Set("Referer", jw+"/jwapp/sys/homeapp/home/index.html?contextPath=/jwapp")
			if kind != "" {
				req.Header.Set("Content-Type", kind)
			}
			resp, err = s.Do(req)
			if err == nil {
				data, err = io.ReadAll(io.LimitReader(resp.Body, maxSchoolBodyBytes+1))
				resp.Body.Close()
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, nil, ctxErr
				}
				if errors.Is(err, context.Canceled) {
					return nil, nil, context.Canceled
				}
				if len(data) > maxSchoolBodyBytes {
					return nil, nil, errors.New("教务系统响应过大")
				}
				if err == nil && (resp.StatusCode < 502 || resp.StatusCode > 504) {
					break
				}
			} else if ctx.Err() != nil || errors.Is(err, context.Canceled) || isPermanentTLSErr(err) {
				break
			}
		}
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, ctxErr
			}
			if errors.Is(err, context.Canceled) {
				return nil, nil, context.Canceled
			}
			if isPermanentTLSErr(err) {
				return nil, nil, fmt.Errorf("访问 %s 失败: %w", u.Hostname(), errTLSVerify)
			}
			return nil, nil, fmt.Errorf("访问 %s 失败: %s", u.Hostname(), safeNetErr(err))
		}
		if follow && isRedirect(resp.StatusCode) {
			target, locErr := resp.Location()
			if locErr != nil || !trusted(target) {
				return nil, nil, errors.New("SSO 重定向无效")
			}
			if method == http.MethodPost && resp.StatusCode != http.StatusTemporaryRedirect && resp.StatusCode != http.StatusPermanentRedirect {
				method, body, kind, attempts = http.MethodGet, nil, "", 3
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
		s := strings.ToLower(strings.TrimSpace(x))
		return s != "" && s != "0" && s != "false" && s != "no" && s != "off" && s != "null" && s != "none"
	case json.Number:
		n, err := x.Float64()
		return err == nil && n != 0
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
	msg := strings.ToLower(r.Msg)
	for _, word := range []string{"验证码", "滑动", "人机", "二次验证", "mfa", "设备"} {
		if strings.Contains(msg, word) {
			return true
		}
	}
	return false
}

func (s *session) consume(ctx context.Context, target string) error {
	base, _ := url.Parse(sso)
	u, err := base.Parse(target)
	if err != nil || target == "" || !trusted(u) {
		return errors.New("无效的 SSO service 地址")
	}
	r, _, err := s.request(ctx, u.String(), nil, true)
	if err != nil {
		return err
	}
	if r.StatusCode/100 != 2 || !strings.EqualFold(r.Request.URL.Hostname(), jwHost) {
		return errors.New("SSO 未跳转至教务系统")
	}
	r, _, err = s.request(ctx, appURL+"/*default/index.do?THEME=indigo&forceApp=cjzhcxapp", nil, false)
	if err != nil {
		return err
	}
	if r.StatusCode/100 != 2 {
		return errors.New("教务系统会话注册失败")
	}
	return nil
}

func (s *session) saveCookies() error {
	if err := saveJSON(s.app.path(cookieFile), s.jar().snapshot()); err != nil {
		return err
	}
	s.jar().markClean()
	return nil
}

func (s *session) renew(ctx context.Context) (bool, error) {
	login, _ := url.Parse(loginURL)
	hasTGC := func(j *jar) bool {
		return slices.ContainsFunc(j.Cookies(login), func(c *http.Cookie) bool {
			return c.Name == "TGC" && c.Value != ""
		})
	}
	if !hasTGC(s.jar()) {
		return false, nil
	}
	keep := slices.DeleteFunc(s.jar().snapshot(), func(c cookie) bool {
		d := strings.TrimPrefix(c.Domain, ".")
		return d != "sso.bistu.edu.cn" && !strings.HasSuffix("sso.bistu.edu.cn", "."+d)
	})
	renewJar := newJar(keep)
	if !hasTGC(renewJar) {
		return false, nil
	}
	s.Jar = renewJar
	r, _, err := s.request(ctx, loginURL, nil, false)
	if err != nil {
		return false, err
	}
	if !isRedirect(r.StatusCode) {
		return false, nil
	}
	loc, locErr := r.Location()
	if locErr != nil || !trusted(loc) || !strings.EqualFold(loc.Hostname(), jwHost) || loc.Query().Get("ticket") == "" {
		return false, nil
	}
	if consumeErr := s.consume(ctx, loc.String()); consumeErr != nil {
		if ctx.Err() != nil || errors.Is(consumeErr, context.Canceled) || isPermanentTLSErr(consumeErr) {
			return false, consumeErr
		}
		return false, nil
	}
	return true, nil
}

func (s *session) passwordLogin(ctx context.Context, c config) error {
	s.Jar = newJar(nil)
	r, _, err := s.request(ctx, loginURL, nil, false)
	if err != nil {
		return err
	}
	if s.jar().value("COOKIE_INFO") == "" && isRedirect(r.StatusCode) {
		loc, err := r.Location()
		if err != nil {
			return errors.New("SSO 登录跳转无效")
		}
		if _, _, err = s.request(ctx, loc.String(), nil, true); err != nil {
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
	r, data, err := s.request(ctx, sso+"/api/reset/rules", nil, true)
	if err != nil {
		return err
	}
	if r.StatusCode/100 != 2 {
		return fmt.Errorf("获取 SSO 公钥失败 (HTTP %d)", r.StatusCode)
	}
	if json.Unmarshal(data, &rules) != nil || rules.Code != 200 {
		return errors.New("获取 SSO 公钥失败")
	}
	cipher, err := encryptSM2(c.JWXT.Password, rules.Data.Encrypt.PublicKey)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{"username": c.JWXT.Username, "password": cipher, "flowKey": handshake.Data.FlowKey})
	if err != nil {
		return errors.New("构造 SSO 登录请求失败")
	}
	r, data, err = s.request(ctx, submitURL, body, false)
	if err != nil {
		return err
	}
	if json.Unmarshal(data, &reply) != nil {
		if r.StatusCode/100 != 2 {
			return fmt.Errorf("SSO 登录失败 (HTTP %d)", r.StatusCode)
		}
		return errors.New("SSO 登录响应无效")
	}
	if r.StatusCode/100 != 2 || reply.Code != 666666 {
		if reply.risk() {
			return verification
		}
		return fmt.Errorf("SSO 登录失败 (code=%d)", reply.Code)
	}
	return s.consume(ctx, reply.Data.Service)
}

type row map[string]any
type apiReply struct {
	Code  string
	Datas struct {
		Cxwdcj  struct{ Rows []row }
		Details *struct{ ItemScores []row }
	}
}

func (s *session) query(ctx context.Context, raw string, form url.Values) (apiReply, error) {
	var p apiReply
	r, data, err := s.request(ctx, raw, []byte(form.Encode()), false)
	if err != nil {
		return p, err
	}
	if r.StatusCode/100 == 3 || r.StatusCode == http.StatusUnauthorized || r.StatusCode == http.StatusForbidden {
		return p, expired
	}
	if r.StatusCode/100 != 2 {
		return p, fmt.Errorf("教务系统 HTTP %d", r.StatusCode)
	}
	if !strings.Contains(strings.ToLower(r.Header.Get("Content-Type")), "json") {
		return p, expired
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil || p.Code != "0" {
		return p, errors.New("成绩接口失败或响应无效")
	}
	var trailing any
	if dec.Decode(&trailing) != io.EOF {
		return p, errors.New("成绩接口失败或响应无效")
	}
	return p, nil
}

func scalarText(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", true
	case string:
		return x, true
	case json.Number:
		return x.String(), true
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), true
	default:
		return "", false
	}
}

func text(v any) string {
	s, ok := scalarText(v)
	if ok {
		return s
	}
	return fmt.Sprint(v)
}

func parsePageRowsForUser(p apiReply, expectedUser string) ([]grade, error) {
	rows := p.Datas.Cxwdcj.Rows
	if rows == nil {
		return nil, errors.New("成绩接口缺少 rows")
	}
	wantUser := strings.TrimSpace(expectedUser)
	grades := make([]grade, 0, len(rows))
	for _, r := range rows {
		if r == nil {
			return nil, errors.New("成绩行无效")
		}
		if rawUser, hasUser := r["XH"]; hasUser && rawUser != nil {
			gotUser, okUser := scalarText(rawUser)
			if !okUser {
				return nil, errors.New("成绩行学号字段格式异常")
			}
			if gotUser = strings.TrimSpace(gotUser); gotUser != "" && wantUser != "" && gotUser != wantUser {
				return nil, accountMismatch
			}
		}
		term, okTerm := scalarText(r["XNXQDM"])
		no, okNo := scalarText(r["KCH"])
		name, okName := scalarText(r["KCM"])
		credit, okCredit := scalarText(r["XF"])
		id, okID := scalarText(r["WID"])
		rawScore, hasScore := r["XSZCJ"]
		score, okScore := scalarText(rawScore)
		score = strings.TrimSpace(score)
		if !okTerm || !okNo || !okName || !okCredit || !okID || !hasScore || rawScore == nil || !okScore || score == "" {
			return nil, errors.New("成绩行缺少有效成绩字段或格式异常")
		}
		term = strings.TrimSpace(term)
		no = strings.TrimSpace(no)
		name = strings.TrimSpace(name)
		credit = strings.TrimSpace(credit)
		id = strings.TrimSpace(id)
		if no == "" && id == "" && name == "" {
			return nil, errors.New("成绩行缺少课程标识")
		}
		if name == "" {
			name = "未知课程"
		}
		grades = append(grades, grade{
			Term:   term,
			No:     no,
			Name:   name,
			Score:  score,
			Credit: credit,
			ID:     id,
			Items:  truth(r["FXCJ"]),
		})
	}
	return grades, nil
}

func (s *session) pages(ctx context.Context) ([]grade, error) {
	return s.pagesForUser(ctx, "")
}

func (s *session) pagesForUser(ctx context.Context, expectedUser string) ([]grade, error) {
	var grades []grade
	seen := map[string]bool{}
	pageSize := strconv.Itoa(gradePageSize)
	for page := 1; page <= maxGradePages; page++ {
		p, err := s.query(ctx, listURL, url.Values{"pageSize": {pageSize}, "pageNumber": {strconv.Itoa(page)}})
		if err != nil {
			return nil, err
		}
		pageGrades, err := parsePageRowsForUser(p, expectedUser)
		if err != nil {
			return nil, err
		}
		grades = append(grades, pageGrades...)
		if len(pageGrades) < gradePageSize {
			return grades, nil
		}
		signature := make([][5]string, 0, len(pageGrades))
		for _, g := range pageGrades {
			signature = append(signature, [5]string{g.ID, g.No, g.Term, g.Name, g.Score})
		}
		key, _ := json.Marshal(signature)
		if seen[string(key)] {
			return nil, errors.New("成绩列表分页返回重复页面")
		}
		seen[string(key)] = true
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
		s.app.logf("获取课程「%s」明细失败: %v", g.Name, err)
		return nil
	}
	s.persistRefreshedCookies()
	if p.Datas.Details == nil {
		s.app.logf("课程「%s」明细响应缺少 details 字段", g.Name)
		return nil
	}
	for _, item := range p.Datas.Details.ItemScores {
		val, ok := scalarText(item["value"])
		if !ok {
			continue
		}
		val = strings.TrimSpace(val)
		switch item["code"] {
		case "PSCJ":
			g.Usual = val
		case "QMCJ":
			g.Final = val
		}
	}
	return nil
}

func (s *session) persistRefreshedCookies() {
	if !s.jar().changed() {
		return
	}
	if err := s.saveCookies(); err != nil {
		s.app.logf("保存更新后的 Cookie 失败: %v", err)
	}
}

func (s *session) hasCookiesFor(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(s.jar().Cookies(u), func(c *http.Cookie) bool {
		return c.Value != ""
	})
}

func (s *session) fetch(ctx context.Context, c config) ([]grade, error) {
	raw, err := os.ReadFile(s.app.path(cookieFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var cs []cookie
	if len(bytes.TrimSpace(raw)) > 0 {
		if parsed, parseErr := parseCookies(string(raw), false); parseErr != nil {
			s.app.logf("本地 Cookie 文件无效，将重新登录")
		} else {
			cs = parsed
		}
	}
	s.Jar = newJar(cs)
	user := c.JWXT.Username
	if s.hasCookiesFor(listURL) {
		gs, err := s.pagesForUser(ctx, user)
		if err == nil {
			s.persistRefreshedCookies()
			return gs, nil
		}
		if errors.Is(err, accountMismatch) {
			s.app.logf("本地会话属于其他学号，将清除并重新登录")
			_ = os.Remove(s.app.path(cookieFile))
			s.Jar = newJar(nil)
		} else if !errors.Is(err, expired) {
			return nil, err
		}
	}
	renewed, err := s.renew(ctx)
	if err != nil {
		return nil, err
	}
	if renewed {
		gs, err := s.pagesForUser(ctx, user)
		if err == nil {
			if saveErr := s.saveCookies(); saveErr != nil {
				s.app.logf("保存更新后的 Cookie 失败: %v", saveErr)
			}
			return gs, nil
		}
		if !errors.Is(err, expired) && !errors.Is(err, accountMismatch) {
			return nil, err
		}
		// TGC renewal produced a session that cannot query grades for this user; drop stale cookies and fall back once to full login when credentials are present.
		_ = os.Remove(s.app.path(cookieFile))
		if c.JWXT.Username == "" || c.JWXT.Password == "" {
			return nil, fmt.Errorf("重新登录后%w", err)
		}
	}
	if err = s.passwordLogin(ctx, c); err != nil {
		return nil, err
	}
	gs, err := s.pagesForUser(ctx, user)
	if err == nil {
		if saveErr := s.saveCookies(); saveErr != nil {
			s.app.logf("保存更新后的 Cookie 失败: %v", saveErr)
		}
		return gs, nil
	}
	if errors.Is(err, expired) {
		return nil, fmt.Errorf("重新登录后%w", expired)
	}
	return nil, err
}
