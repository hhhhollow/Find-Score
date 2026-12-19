package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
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
)

var (
	expired         = errors.New("教务系统会话已失效")
	accountMismatch = errors.New("当前会话学号与配置不匹配")
	verification    = errors.New("教务系统触发风控验证，请在浏览器登录后执行 find-score cookie -i")
)

func isRedirect(code int) bool {
	switch code {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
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

func (s *session) request(ctx context.Context, raw string, body []byte) (*http.Response, []byte, error) {
	method, attempts, kind := http.MethodGet, 3, ""
	switch {
	case body != nil && raw == submitURL:
		// Never replay a password submission.
		method, attempts, kind = http.MethodPost, 1, "application/json"
	case body != nil:
		method, attempts, kind = http.MethodPost, 2, "application/x-www-form-urlencoded"
	}

	var resp *http.Response
	var data []byte
	err := retryRequest(ctx, attempts, func() (error, bool) {
		// The HTTP client adds cookies to each request, so retries need a fresh one.
		req, err := http.NewRequestWithContext(ctx, method, raw, bytes.NewReader(body))
		if err != nil || !trusted(req.URL) {
			return errors.New("已拒绝非 BISTU HTTPS 地址"), false
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
		req.Header.Set("Referer", jw+"/jwapp/sys/homeapp/home/index.html?contextPath=/jwapp")
		if kind != "" {
			req.Header.Set("Content-Type", kind)
		}
		resp, data, err = readResponse(s.Client, req, maxSchoolBodyBytes)
		if err != nil {
			cause, retry := requestFailure(ctx, err)
			return fmt.Errorf("访问 %s 失败: %w", req.URL.Hostname(), cause), retry
		}
		if len(data) > maxSchoolBodyBytes {
			return errors.New("教务系统响应过大"), false
		}
		code := resp.StatusCode
		retry := code >= 502 && code <= 504
		if method == http.MethodGet && (code >= 500 || code == http.StatusTooManyRequests) {
			return fmt.Errorf("访问 %s 失败 (HTTP %d)", req.URL.Hostname(), code), retry
		}
		return ctx.Err(), retry
	})
	return resp, data, err
}

// Only SSO GETs follow redirects. Every hop is checked by request.
func (s *session) follow(ctx context.Context, raw string) (*http.Response, []byte, error) {
	for range maxRedirects + 1 {
		r, data, err := s.request(ctx, raw, nil)
		if err != nil || !isRedirect(r.StatusCode) {
			return r, data, err
		}
		target, err := r.Location()
		if err != nil {
			return nil, nil, errors.New("SSO 重定向无效")
		}
		raw = target.String()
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
	r, _, err := s.follow(ctx, u.String())
	if err != nil {
		return err
	}
	if r.StatusCode/100 != 2 || !strings.EqualFold(r.Request.URL.Hostname(), jwHost) {
		return fmt.Errorf("SSO 未跳转至教务系统: %w", expired)
	}
	r, _, err = s.request(ctx, appURL+"/*default/index.do?THEME=indigo&forceApp=cjzhcxapp", nil)
	if err != nil {
		return err
	}
	if r.StatusCode/100 != 2 {
		return fmt.Errorf("教务系统会话注册失败: %w", expired)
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
	r, _, err := s.request(ctx, loginURL, nil)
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
	err = s.consume(ctx, loc.String())
	if errors.Is(err, expired) {
		return false, nil
	}
	return err == nil, err
}

func (s *session) passwordLogin(ctx context.Context, c config) error {
	s.Jar = newJar(nil)
	r, _, err := s.request(ctx, loginURL, nil)
	if err != nil {
		return err
	}
	if s.jar().value("COOKIE_INFO") == "" && isRedirect(r.StatusCode) {
		loc, err := r.Location()
		if err != nil {
			return errors.New("SSO 登录跳转无效")
		}
		if _, _, err = s.follow(ctx, loc.String()); err != nil {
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
	r, data, err := s.follow(ctx, sso+"/api/reset/rules")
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
	r, data, err = s.request(ctx, submitURL, body)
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
