package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

const (
	maxCookieInputBytes = 1 << 20
	ssoDomain           = ".sso.bistu.edu.cn"
	maxCookieUnix       = 253402300799 // Last second representable in RFC3339.
)

func defaultCookieDomain(name string) string {
	if strings.TrimSpace(name) == "TGC" {
		return ssoDomain
	}
	return jwHost
}

var campus = regexp.MustCompile(`^([a-z0-9-]+\.)*bistu\.edu\.cn$`)

func trusted(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.User == nil && (u.Port() == "" || u.Port() == "443") && campus.MatchString(strings.ToLower(u.Hostname()))
}

type cookie struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	Quoted  bool   `json:"quoted,omitempty"`
	Domain  string `json:"domain"`
	Path    string `json:"path"`
	Secure  bool   `json:"secure"`
	Expires string `json:"expires,omitempty"`
}

func (c cookie) expiry() (time.Time, bool) {
	if c.Expires == "" {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, c.Expires)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func (c cookie) expired(now time.Time) bool {
	t, ok := c.expiry()
	return ok && !t.After(now)
}

var errCookie = errors.New("无效 Cookie，请检查名称、值及 bistu.edu.cn 域名")

// Browser exports use Unix seconds, sometimes fractional. Our saved sessions
// use RFC3339Nano. A malformed timestamp must not become a permanent cookie.
func cookieExpiration(obj map[string]json.RawMessage) (string, error) {
	raw := obj["expirationDate"]
	if len(raw) == 0 || isJSONNull(raw) {
		raw = obj["expires"]
	}
	if len(raw) == 0 || isJSONNull(raw) {
		return "", nil
	}
	trimmed := bytes.TrimSpace(raw)
	s := string(trimmed)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		if json.Unmarshal(trimmed, &s) != nil {
			return "", errCookie
		}
		if s == "" {
			return "", nil
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			return t.UTC().Format(time.RFC3339Nano), nil
		}
		if t, err := http.ParseTime(s); err == nil {
			return t.UTC().Format(time.RFC3339Nano), nil
		}
	}
	n, ok := number(s)
	if ok && n == -1 { // Session cookie in browser exports.
		return "", nil
	}
	if !ok || n < 0 || n >= maxCookieUnix+1 {
		return "", errCookie
	}
	secs := int64(n)
	return time.Unix(secs, int64((n-float64(secs))*1e9)).UTC().Format(time.RFC3339Nano), nil
}

func parseCookieArray(raw string, importing bool) ([]cookie, error) {
	// Browser exports can include unrelated boolean or numeric attributes.
	var objects []map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &objects) != nil {
		return nil, errCookie
	}
	entries := make([]cookie, 0, len(objects))
	for _, obj := range objects {
		fields := map[string]string{"path": "/"}
		hasDomain := false
		for _, k := range []string{"name", "value", "domain", "path"} {
			v, ok := obj[k]
			if !ok && (k == "domain" || k == "path") {
				continue
			}
			var s string
			if isJSONNull(v) || json.Unmarshal(v, &s) != nil {
				return nil, errCookie
			}
			fields[k] = s
			if k == "domain" {
				hasDomain = true
			}
		}
		if !hasDomain {
			fields["domain"] = defaultCookieDomain(fields["name"])
		}
		exp, err := cookieExpiration(obj)
		if err != nil {
			if importing {
				return nil, err
			}
			continue
		}
		var quoted bool
		if v, ok := obj["quoted"]; ok && !isJSONNull(v) {
			if json.Unmarshal(v, &quoted) != nil {
				if importing {
					return nil, errCookie
				}
				continue
			}
		}
		entries = append(entries, cookie{
			Name:    fields["name"],
			Value:   fields["value"],
			Quoted:  quoted,
			Domain:  fields["domain"],
			Path:    fields["path"],
			Secure:  true,
			Expires: exp,
		})
	}
	return entries, nil
}

func parseCookieObject(raw string) ([]cookie, error) {
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil, errCookie
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	entries := make([]cookie, 0, len(keys))
	for _, k := range keys {
		var s string
		if isJSONNull(m[k]) || json.Unmarshal(m[k], &s) != nil {
			return nil, errCookie
		}
		entries = append(entries, cookie{
			Name:   k,
			Value:  s,
			Domain: defaultCookieDomain(k),
			Path:   "/",
			Secure: true,
		})
	}
	return entries, nil
}

func parseCookieHeader(raw string) []cookie {
	if len(raw) >= len("cookie:") && strings.EqualFold(raw[:len("cookie:")], "cookie:") {
		raw = strings.TrimSpace(raw[len("cookie:"):])
	}
	var entries []cookie
	for _, part := range strings.Split(raw, ";") {
		if k, v, ok := strings.Cut(part, "="); ok {
			entries = append(entries, cookie{
				Name:   k,
				Value:  strings.TrimSpace(v),
				Domain: defaultCookieDomain(k),
				Path:   "/",
				Secure: true,
			})
		}
	}
	return entries
}

func parseCookies(raw string, importing bool) ([]cookie, error) {
	raw = strings.TrimSpace(raw)
	var entries []cookie
	var err error
	switch {
	case strings.HasPrefix(raw, "["):
		entries, err = parseCookieArray(raw, importing)
	case strings.HasPrefix(raw, "{"):
		entries, err = parseCookieObject(raw)
	case importing:
		entries = parseCookieHeader(raw)
	default:
		return nil, errCookie
	}
	if err != nil {
		return nil, err
	}
	now := time.Now()
	result := entries[:0]
	for _, c := range entries {
		c.Domain = strings.ToLower(strings.TrimSpace(c.Domain))
		c.Name = strings.TrimSpace(c.Name)
		if !c.Quoted && len(c.Value) >= 2 && c.Value[0] == '"' && c.Value[len(c.Value)-1] == '"' {
			c.Value = c.Value[1 : len(c.Value)-1]
			c.Quoted = true
		}
		if c.Path == "" {
			c.Path = "/"
		}
		if !campus.MatchString(strings.TrimPrefix(c.Domain, ".")) || !strings.HasPrefix(c.Path, "/") || c.valid() != nil {
			if importing {
				return nil, errCookie
			}
			continue
		}
		if c.expired(now) {
			continue
		}
		result = append(result, c)
	}
	if importing && len(result) == 0 {
		return nil, errCookie
	}
	return result, nil
}

func (c cookie) valid() error {
	return (&http.Cookie{Name: c.Name, Value: c.Value, Quoted: c.Quoted, Domain: c.Domain, Path: c.Path, Secure: true}).Valid()
}

func (c cookie) forJar() *http.Cookie {
	domain := ""
	if strings.HasPrefix(c.Domain, ".") {
		domain = c.Domain
	}
	hc := &http.Cookie{Name: c.Name, Value: c.Value, Quoted: c.Quoted, Domain: domain, Path: c.Path, Secure: true}
	if t, ok := c.expiry(); ok {
		hc.Expires = t
	}
	return hc
}

type jar struct {
	mu      sync.Mutex
	inner   *cookiejar.Jar
	entries []cookie
	dirty   bool
}

func newJar(cs []cookie) *jar {
	j, _ := cookiejar.New(nil)
	a := &jar{inner: j}
	now := time.Now()
	for _, c := range cs {
		if c.expired(now) {
			continue
		}
		u := &url.URL{Scheme: "https", Host: strings.TrimPrefix(c.Domain, "."), Path: c.Path}
		a.SetCookies(u, []*http.Cookie{c.forJar()})
	}
	a.markClean()
	return a
}

func (j *jar) Cookies(u *url.URL) []*http.Cookie {
	if !trusted(u) {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	cs := j.inner.Cookies(u)
	if !strings.EqualFold(u.Hostname(), strings.TrimPrefix(ssoDomain, ".")) {
		cs = slices.DeleteFunc(cs, func(c *http.Cookie) bool { return c.Name == "TGC" })
	}
	return cs
}

func (j *jar) SetCookies(u *url.URL, cs []*http.Cookie) {
	if !trusted(u) {
		return
	}
	host := strings.ToLower(u.Hostname())
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, c := range cs {
		cc := *c
		hostOnly := cc.Domain == ""
		var d, storedDomain string
		if hostOnly {
			d = host
			storedDomain = host
			cc.Domain = ""
		} else {
			d = strings.TrimPrefix(strings.ToLower(cc.Domain), ".")
			storedDomain = "." + d
			cc.Domain = storedDomain
		}
		if !campus.MatchString(d) || (host != d && !strings.HasSuffix(host, "."+d)) {
			continue
		}
		path := cc.Path
		if !strings.HasPrefix(path, "/") {
			path = "/"
			if i := strings.LastIndex(u.Path, "/"); i > 0 {
				path = u.Path[:i]
			}
			cc.Path = path
		}
		cc.Secure = true
		if cc.Valid() != nil {
			continue
		}
		now := time.Now()
		if cc.MaxAge > 0 {
			// Use the same absolute deadline in the HTTP jar and on disk.
			seconds := min(int64(cc.MaxAge), maxCookieUnix-now.Unix())
			cc.Expires = time.Unix(now.Unix()+seconds, int64(now.Nanosecond())).UTC()
			cc.MaxAge = 0
		}
		j.inner.SetCookies(u, []*http.Cookie{&cc})
		idx := slices.IndexFunc(j.entries, func(v cookie) bool {
			return v.Name == cc.Name && strings.TrimPrefix(v.Domain, ".") == d && v.Path == path
		})
		if cc.MaxAge < 0 || cc.MaxAge == 0 && !cc.Expires.IsZero() && !cc.Expires.After(now) {
			if idx >= 0 {
				j.entries = slices.Delete(j.entries, idx, idx+1)
				j.dirty = true
			}
			continue
		}
		exp := ""
		if !cc.Expires.IsZero() {
			exp = cc.Expires.UTC().Format(time.RFC3339Nano)
		}
		next := cookie{Name: cc.Name, Value: cc.Value, Quoted: cc.Quoted, Domain: storedDomain, Path: path, Secure: true, Expires: exp}
		if idx >= 0 {
			if j.entries[idx] != next {
				j.entries[idx] = next
				j.dirty = true
			}
		} else {
			j.entries = append(j.entries, next)
			j.dirty = true
		}
	}
}

func (j *jar) value(name string) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	for i := len(j.entries) - 1; i >= 0; i-- {
		if j.entries[i].Name == name && !j.entries[i].expired(now) {
			return j.entries[i].Value
		}
	}
	return ""
}

func (j *jar) snapshot() []cookie {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	out := make([]cookie, 0, len(j.entries))
	for _, c := range j.entries {
		if !c.expired(now) {
			out = append(out, c)
		}
	}
	return out
}

func (j *jar) changed() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.dirty
}

func (j *jar) markClean() {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.dirty = false
}

func stripBracketedPaste(b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte("\x1b[200~"), nil)
	b = bytes.ReplaceAll(b, []byte("\x1b[201~"), nil)
	return b
}

func readTTYInput(r io.Reader, limit int) ([]byte, error) {
	var buf []byte
	chunk := make([]byte, 4096)
	prevCR := false
	for {
		n, err := r.Read(chunk)
		for i := 0; i < n; i++ {
			c := chunk[i]
			switch c {
			case 0x03: // Ctrl+C
				return nil, context.Canceled
			case 0x04: // Ctrl+D
				return stripBracketedPaste(buf), nil
			case 0x7f, 0x08: // Backspace
				prevCR = false
				if len(buf) > 0 {
					_, size := utf8.DecodeLastRune(buf)
					buf = buf[:len(buf)-size]
				}
				continue
			case '\r', '\n':
				if c == '\n' && prevCR {
					prevCR = false
					continue
				}
				if c == '\r' && i+1 < n && chunk[i+1] == '\n' {
					i++
					prevCR = false
				} else {
					prevCR = c == '\r'
				}
				if i+1 < n {
					buf = append(buf, '\n')
					if len(buf) > limit {
						return nil, errors.New("Cookie 输入过大")
					}
					continue
				}
				cleaned := stripBracketedPaste(buf)
				trimmed := bytes.TrimSpace(cleaned)
				if len(trimmed) == 0 {
					return cleaned, nil
				}
				jsonLike := trimmed[0] == '[' || trimmed[0] == '{'
				if !jsonLike || json.Valid(trimmed) || bytes.HasSuffix(buf, []byte("\n")) {
					return cleaned, nil
				}
				buf = append(buf, '\n')
				if len(buf) > limit {
					return nil, errors.New("Cookie 输入过大")
				}
				continue
			default:
				prevCR = false
				buf = append(buf, c)
				if len(buf) > limit {
					return nil, errors.New("Cookie 输入过大")
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return stripBracketedPaste(buf), nil
			}
			return nil, err
		}
	}
}

func readSecretTTY(ctx context.Context, fd int, r io.Reader, limit int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	defer func() { _ = term.Restore(fd, oldState) }()
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := readTTYInput(r, limit)
		ch <- result{data, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		return res.data, res.err
	}
}

func readStreamWithContext(ctx context.Context, r io.Reader, limit int) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
		ch <- result{data, err}
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		if len(res.data) > limit {
			return nil, errors.New("Cookie 输入过大")
		}
		return res.data, nil
	}
}

func (a *app) cookieAccount() (string, string, error) {
	user, err := a.configuredUsername()
	if err != nil {
		return "", "", fmt.Errorf("配置文件无效，无法确认当前学号归属: %w", err)
	}
	owner, err := a.currentAccountOwner()
	if err != nil {
		return "", "", err
	}
	if owner != "" && user == "" {
		return "", "", errors.New("请先配置 jwxt.username，避免操作其他账号的会话")
	}
	return user, owner, nil
}

func hasCookieValue(cs []cookie, name string) bool {
	return slices.ContainsFunc(cs, func(c cookie) bool {
		return c.Name == name && c.Value != ""
	})
}

func (a *app) showCookieSummary() error {
	user, owner, err := a.cookieAccount()
	if err != nil {
		return err
	}
	readPath := a.path(cookieFile)
	if want := accountID(user); owner != "" && owner != want {
		dir := filepath.Join(a.path(accountsDir), want)
		if err := checkAccountDir(dir); err != nil {
			return err
		}
		readPath = filepath.Join(dir, cookieFile)
	}
	raw, err := os.ReadFile(readPath)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(a.stdout, "尚未创建 Cookie 文件")
		return nil
	}
	if err != nil {
		return err
	}
	cs, err := parseCookies(string(raw), false)
	if err != nil {
		return err
	}
	info, err := os.Stat(readPath)
	if err != nil {
		return err
	}
	names := make([]string, 0, len(cs))
	for _, c := range cs {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	fmt.Fprintf(a.stdout, "最后更新: %s\n包含项 (%d): %s\n关键凭据: _WEU=%t, GS_SESSIONID=%t\n",
		info.ModTime().Format(time.DateTime), len(cs), strings.Join(names, ", "),
		hasCookieValue(cs, "_WEU"), hasCookieValue(cs, "GS_SESSIONID"))
	return nil
}

func (a *app) readCookieInput(ctx context.Context) ([]byte, error) {
	if a.stdinIsTTY {
		if f, ok := a.stdin.(*os.File); ok {
			fmt.Fprintln(a.stdout, "粘贴 Cookie 后按回车（隐藏输入；支持长粘贴及多行 JSON，也可按 Ctrl+D 提交或使用 pbpaste | find-score cookie -i）")
			raw, err := readSecretTTY(ctx, int(f.Fd()), a.stdin, maxCookieInputBytes)
			fmt.Fprintln(a.stdout)
			return raw, err
		}
	}
	return readStreamWithContext(ctx, a.stdin, maxCookieInputBytes)
}

func (a *app) manageCookie(ctx context.Context, importing, clear bool) error {
	if !importing && !clear {
		return a.showCookieSummary()
	}
	var cs []cookie
	if importing {
		raw, err := a.readCookieInput(ctx)
		if err != nil {
			return err
		}
		cs, err = parseCookies(string(raw), true)
		if err != nil {
			return err
		}
	}
	f, err := a.lock(ctx, 15*time.Second)
	if err != nil {
		if isWouldBlock(err) {
			return fmt.Errorf("后台正在查询中，等待锁超时，请稍后再试 (%w)", err)
		}
		return err
	}
	defer f.Close()
	user, owner, err := a.cookieAccount()
	if err != nil {
		return err
	}
	path := a.path(cookieFile)
	if clear {
		// Clearing an unmarked legacy cookie does not establish who owns the cache.
		if owner != "" {
			if err := a.switchAccount(ctx, user, false); err != nil {
				return err
			}
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		fmt.Fprintln(a.stdout, "已清理 Cookie")
		return nil
	}
	s := a.newSession(cs)
	defer s.CloseIdleConnections()
	p, err := s.query(ctx, listURL, url.Values{"pageSize": {"1"}, "pageNumber": {"1"}})
	if err == nil {
		_, err = parsePageRowsForUser(p, user)
	}
	if err != nil {
		return fmt.Errorf("Cookie 校验失败，未覆盖本地文件: %w", err)
	}
	saved := s.jar().snapshot()
	if !s.hasCookiesFor(listURL) {
		return errors.New("Cookie 校验失败，未保留有效教务会话，未覆盖本地文件")
	}
	if err := a.switchAccount(ctx, user, true); err != nil {
		return err
	}
	if err = saveJSON(path, saved); err == nil {
		fmt.Fprintf(a.stdout, "已验证并保存 %d 个 Cookie\n", len(saved))
	}
	return err
}
