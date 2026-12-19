package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

const (
	maxCookieInputBytes = 1 << 20
	ssoDomain           = ".sso.bistu.edu.cn"
	maxCookieUnix       = 253402300799 // Last second representable in RFC3339.
)

func newCookie(name, value string) cookie {
	name = strings.TrimSpace(name)
	domain := jwHost
	if name == "TGC" {
		domain = ssoDomain
	}
	return cookie{Name: name, Value: value, Domain: domain, Path: "/", Secure: true}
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
	return t, err == nil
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
	s := string(raw)
	if raw[0] == '"' {
		if json.Unmarshal(raw, &s) != nil {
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
		var name, value string
		if !cookieString(obj["name"], &name) || !cookieString(obj["value"], &value) {
			return nil, errCookie
		}
		c := newCookie(name, value)
		if v := obj["domain"]; v != nil && !cookieString(v, &c.Domain) {
			return nil, errCookie
		}
		if v := obj["path"]; v != nil && !cookieString(v, &c.Path) {
			return nil, errCookie
		}
		var err error
		c.Expires, err = cookieExpiration(obj)
		if v := obj["quoted"]; err != nil || v != nil && json.Unmarshal(v, &c.Quoted) != nil {
			if importing {
				return nil, errCookie
			}
			continue
		}
		entries = append(entries, c)
	}
	return entries, nil
}

func cookieString(raw json.RawMessage, dst *string) bool {
	return !isJSONNull(raw) && json.Unmarshal(raw, dst) == nil
}

func parseCookieObject(raw string) ([]cookie, error) {
	var m map[string]*string
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil, errCookie
	}
	entries := make([]cookie, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if m[k] == nil {
			return nil, errCookie
		}
		entries = append(entries, newCookie(k, *m[k]))
	}
	return entries, nil
}

func parseCookieHeader(raw string) []cookie {
	if key, value, ok := strings.Cut(raw, ":"); ok && strings.EqualFold(key, "cookie") {
		raw = strings.TrimSpace(value)
	}
	var entries []cookie
	for part := range strings.SplitSeq(raw, ";") {
		if k, v, ok := strings.Cut(part, "="); ok {
			entries = append(entries, newCookie(k, strings.TrimSpace(v)))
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
		if !c.Quoted && len(c.Value) >= 2 && c.Value[0] == '"' && c.Value[len(c.Value)-1] == '"' {
			c.Value = c.Value[1 : len(c.Value)-1]
			c.Quoted = true
		}
		if c.Path == "" {
			c.Path = "/"
		}
		if !campus.MatchString(strings.TrimPrefix(c.Domain, ".")) || !strings.HasPrefix(c.Path, "/") || c.httpCookie().Valid() != nil {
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

func (a *app) savedCookies() ([]cookie, error) {
	raw, err := os.ReadFile(a.path(cookieFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil, err
	}
	cs, err := parseCookies(string(raw), false)
	if err != nil {
		a.logf("本地 Cookie 文件无效，将重新登录")
		return nil, nil
	}
	return cs, nil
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
					c = '\n'
				}
				prevCR = c == '\r'
				if i+1 == n {
					cleaned := stripBracketedPaste(buf)
					trimmed := bytes.TrimSpace(cleaned)
					jsonLike := bytes.HasPrefix(trimmed, []byte("[")) || bytes.HasPrefix(trimmed, []byte("{"))
					if !jsonLike || json.Valid(trimmed) || bytes.HasSuffix(buf, []byte("\n")) {
						return cleaned, nil
					}
				}
				c = '\n'
			default:
				prevCR = false
			}
			buf = append(buf, c)
			if len(buf) > limit {
				return nil, errors.New("Cookie 输入过大")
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

func (a *app) readCookieInput(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	input := a.stdin
	f, ok := input.(*os.File)
	tty := a.stdinIsTTY && ok
	if tty {
		fmt.Fprintln(a.stdout, "粘贴 Cookie 后按回车（隐藏输入；支持长粘贴及多行 JSON，也可按 Ctrl+D 提交或使用 pbpaste | find-score cookie -i）")
		defer fmt.Fprintln(a.stdout)
		fd := int(f.Fd())
		oldState, err := term.MakeRaw(fd)
		if err != nil {
			return nil, err
		}
		defer term.Restore(fd, oldState)
	}

	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		var res result
		if tty {
			res.data, res.err = readTTYInput(input, maxCookieInputBytes)
		} else {
			res.data, res.err = io.ReadAll(io.LimitReader(input, maxCookieInputBytes+1))
		}
		ch <- res
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if len(res.data) > maxCookieInputBytes {
			return nil, errors.New("Cookie 输入过大")
		}
		return res.data, res.err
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
		if _, err := accountDirExists(dir); err != nil {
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
	if _, err := s.probeUser(ctx, user); err != nil {
		return fmt.Errorf("Cookie 校验失败，未覆盖本地文件: %w", err)
	}
	if !s.hasGradeCookies() {
		return errors.New("Cookie 校验失败，未保留有效教务会话，未覆盖本地文件")
	}
	saved := s.jar().snapshot()
	if err := a.switchAccount(ctx, user, true); err != nil {
		return err
	}
	if err = saveJSON(path, saved); err == nil {
		fmt.Fprintf(a.stdout, "已验证并保存 %d 个 Cookie\n", len(saved))
	}
	return err
}
