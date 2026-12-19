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
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	return err != nil && strings.HasPrefix(err.Error(), "x509: ")
}

func safeNetErr(err error) string {
	if err == nil {
		return ""
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "请求超时"
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		if dnsErr.Timeout() {
			return "DNS 解析超时"
		}
		if dnsErr.IsNotFound {
			return "DNS 解析失败（域名不存在）"
		}
		return "DNS 解析失败"
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return "请求超时"
	}
	if isPermanentTLSErr(err) {
		return errTLSVerify.Error()
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "连接被对端关闭"
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno.Error()
	}
	return fmt.Sprintf("%T", err)
}

// Read one extra byte so callers can distinguish a full response from a truncated one.
func readResponse(client *http.Client, req *http.Request, limit int64) (*http.Response, []byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	return resp, data, err
}

// URLs may contain tickets or notification keys. Only return safe diagnostics.
func requestFailure(ctx context.Context, err error) (error, bool) {
	if ctx.Err() != nil {
		return ctx.Err(), false
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled, false
	}
	if isPermanentTLSErr(err) {
		return errTLSVerify, false
	}
	return errors.New(safeNetErr(err)), true
}

type session struct {
	*http.Client
	app *app
}

func (a *app) newSession(cookies []cookie) *session {
	if a.schoolClient != nil {
		return a.schoolClient(cookies)
	}
	return &session{
		Client: &http.Client{
			Jar:           newJar(cookies),
			Timeout:       schoolTimeout,
			Transport:     schoolTransport(a.path(caFile)),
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
			// Build a fresh request per attempt so http.Client.Do does not duplicate Cookie headers on retries.
			req, err := http.NewRequestWithContext(ctx, method, raw, bytes.NewReader(body))
			if err != nil || !trusted(req.URL) {
				return nil, nil, errors.New("已拒绝非 BISTU HTTPS 地址")
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
			req.Header.Set("Referer", jw+"/jwapp/sys/homeapp/home/index.html?contextPath=/jwapp")
			if kind != "" {
				req.Header.Set("Content-Type", kind)
			}
			resp, data, err = readResponse(s.Client, req, maxSchoolBodyBytes)
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if len(data) > maxSchoolBodyBytes {
				return nil, nil, errors.New("教务系统响应过大")
			}
			if err != nil {
				cause, retry := requestFailure(ctx, err)
				if retry && n+1 < attempts {
					continue
				}
				return nil, nil, fmt.Errorf("访问 %s 失败: %w", req.URL.Hostname(), cause)
			}
			if resp.StatusCode < 502 || resp.StatusCode > 504 {
				break
			}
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
		return !slices.Contains([]string{"", "0", "false", "no", "off", "null", "none"}, s)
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
	keep := slices.DeleteFunc(s.jar().snapshot(), func(c cookie) bool {
		d := strings.TrimPrefix(c.Domain, ".")
		return d != login.Hostname() && !strings.HasSuffix(login.Hostname(), "."+d)
	})
	renewJar := newJar(keep)
	if !slices.ContainsFunc(renewJar.Cookies(login), func(c *http.Cookie) bool {
		return c.Name == "TGC" && c.Value != ""
	}) {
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
	body, _ := json.Marshal(map[string]string{"username": c.JWXT.Username, "password": cipher, "flowKey": handshake.Data.FlowKey})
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
	if dec.Decode(&p) != nil || p.Code != "0" || len(bytes.Trim(data[dec.InputOffset():], " \t\r\n")) != 0 {
		return p, errors.New("成绩接口失败或响应无效")
	}
	return p, nil
}

func scalarText(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", true
	case string:
		return strings.TrimSpace(x), true
	case json.Number:
		return x.String(), true
	default:
		return "", false
	}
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
		user, ok := scalarText(r["XH"])
		if !ok {
			return nil, errors.New("成绩行学号字段格式异常")
		}
		if user != "" && wantUser != "" && user != wantUser {
			return nil, accountMismatch
		}
		term, okTerm := scalarText(r["XNXQDM"])
		no, okNo := scalarText(r["KCH"])
		name, okName := scalarText(r["KCM"])
		credit, okCredit := scalarText(r["XF"])
		id, okID := scalarText(r["WID"])
		score, okScore := scalarText(r["XSZCJ"])
		if !okTerm || !okNo || !okName || !okCredit || !okID || !okScore || score == "" {
			return nil, errors.New("成绩行缺少有效成绩字段或格式异常")
		}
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

// A valid session may have no grades or no XH. Only an explicit XH can identify legacy data.
func (s *session) probeUser(ctx context.Context, expectedUser string) (string, error) {
	p, err := s.query(ctx, listURL, url.Values{"pageSize": {"1"}, "pageNumber": {"1"}})
	if err != nil {
		return "", err
	}
	gs, err := parsePageRowsForUser(p, expectedUser)
	if err != nil || len(gs) == 0 {
		return "", err
	}
	user, _ := scalarText(p.Datas.Cxwdcj.Rows[0]["XH"])
	return user, nil
}

func (s *session) pages(ctx context.Context, expectedUser string) ([]grade, error) {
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

func (s *session) hasGradeCookies() bool {
	u, _ := url.Parse(listURL)
	return slices.ContainsFunc(s.jar().Cookies(u), func(c *http.Cookie) bool {
		return c.Value != ""
	})
}

func (s *session) gradesAfterLogin(ctx context.Context, user string) ([]grade, error) {
	gs, err := s.pages(ctx, user)
	if errors.Is(err, expired) {
		return nil, fmt.Errorf("重新登录后%w", err)
	}
	if err == nil {
		if saveErr := s.saveCookies(); saveErr != nil {
			s.app.logf("保存更新后的 Cookie 失败: %v", saveErr)
		}
	}
	return gs, err
}

func (s *session) fetch(ctx context.Context, c config) ([]grade, error) {
	cs, err := s.app.savedCookies()
	if err != nil {
		return nil, err
	}
	s.Jar = newJar(cs)
	user := c.JWXT.Username
	if s.hasGradeCookies() {
		gs, err := s.pages(ctx, user)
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
		gs, err := s.gradesAfterLogin(ctx, user)
		if !errors.Is(err, expired) && !errors.Is(err, accountMismatch) {
			return gs, err
		}
		// A stale TGC can still issue a ticket. Fall back to password login once.
		_ = os.Remove(s.app.path(cookieFile))
		if user == "" || c.JWXT.Password == "" {
			return nil, err
		}
	}
	if err := s.passwordLogin(ctx, c); err != nil {
		return nil, err
	}
	return s.gradesAfterLogin(ctx, user)
}
