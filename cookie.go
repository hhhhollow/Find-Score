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
	Name   string `json:"name"`
	Value  string `json:"value"`
	Domain string `json:"domain"`
	Path   string `json:"path"`
	Secure bool   `json:"secure"`
}

var errCookie = errors.New("无效 Cookie，请检查名称、值及 bistu.edu.cn 域名")

func parseCookies(raw string, importing bool) ([]cookie, error) {
	raw = strings.TrimSpace(raw)
	var entries []cookie
	switch {
	case strings.HasPrefix(raw, "["):
		// Browser exports can include unrelated boolean or numeric attributes.
		var objects []map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &objects) != nil {
			return nil, errCookie
		}
		for _, obj := range objects {
			fields := map[string]string{"domain": jwHost, "path": "/"}
			for _, k := range []string{"name", "value", "domain", "path"} {
				v, ok := obj[k]
				if !ok && (k == "domain" || k == "path") {
					continue
				}
				var s string
				if string(v) == "null" || json.Unmarshal(v, &s) != nil {
					return nil, errCookie
				}
				fields[k] = s
			}
			entries = append(entries, cookie{fields["name"], fields["value"], fields["domain"], fields["path"], true})
		}
	case strings.HasPrefix(raw, "{"):
		var m map[string]json.RawMessage
		if json.Unmarshal([]byte(raw), &m) != nil {
			return nil, errCookie
		}
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			var s string
			if string(m[k]) == "null" || json.Unmarshal(m[k], &s) != nil {
				return nil, errCookie
			}
			entries = append(entries, cookie{k, s, defaultCookieDomain(k), "/", true})
		}
	case importing:
		if len(raw) >= len("cookie:") && strings.EqualFold(raw[:len("cookie:")], "cookie:") {
			raw = strings.TrimSpace(raw[len("cookie:"):])
		}
		for _, part := range strings.Split(raw, ";") {
			if k, v, ok := strings.Cut(part, "="); ok {
				entries = append(entries, cookie{k, strings.TrimSpace(v), defaultCookieDomain(k), "/", true})
			}
		}
	default:
		return nil, errCookie
	}
	result := entries[:0]
	for _, c := range entries {
		c.Domain = strings.ToLower(strings.TrimSpace(c.Domain))
		c.Name = strings.TrimSpace(c.Name)
		if c.Path == "" {
			c.Path = "/"
		}
		if !campus.MatchString(strings.TrimPrefix(c.Domain, ".")) || !strings.HasPrefix(c.Path, "/") || c.valid() != nil {
			if importing {
				return nil, errCookie
			}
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
	return (&http.Cookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path, Secure: true}).Valid()
}

func (c cookie) forJar() *http.Cookie {
	domain := ""
	if strings.HasPrefix(c.Domain, ".") {
		domain = c.Domain
	}
	return &http.Cookie{Name: c.Name, Value: c.Value, Domain: domain, Path: c.Path, Secure: true}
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
	for _, c := range cs {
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
	return j.inner.Cookies(u)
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
		j.inner.SetCookies(u, []*http.Cookie{&cc})
		idx := slices.IndexFunc(j.entries, func(v cookie) bool {
			return v.Name == cc.Name && v.Domain == storedDomain && v.Path == path
		})
		if cc.MaxAge < 0 || cc.MaxAge == 0 && !cc.Expires.IsZero() && !cc.Expires.After(time.Now()) {
			if idx >= 0 {
				j.entries = slices.Delete(j.entries, idx, idx+1)
				j.dirty = true
			}
			continue
		}
		next := cookie{cc.Name, cc.Value, storedDomain, path, true}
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
	for i := len(j.entries) - 1; i >= 0; i-- {
		if j.entries[i].Name == name {
			return j.entries[i].Value
		}
	}
	return ""
}

func (j *jar) snapshot() []cookie {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.entries)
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

func readSecretTTY(fd, limit int) ([]byte, error) {
	oldState, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	defer func() { _ = term.Restore(fd, oldState) }()
	return readTTYInput(os.Stdin, limit)
}

func (a *app) manageCookie(ctx context.Context, importing, clear bool) error {
	path := a.path(cookieFile)
	if !importing && !clear {
		raw, err := os.ReadFile(path)
		if os.IsNotExist(err) {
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
		info, err := os.Stat(path)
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
			slices.Contains(names, "_WEU"), slices.Contains(names, "GS_SESSIONID"))
		return nil
	}
	var cs []cookie
	if importing {
		var raw []byte
		var err error
		if a.stdinIsTTY {
			fmt.Fprintln(a.stdout, "粘贴 Cookie 后按回车（隐藏输入；支持长粘贴及多行 JSON，也可按 Ctrl+D 提交或使用 pbpaste | find-score cookie -i）")
			raw, err = readSecretTTY(int(os.Stdin.Fd()), maxCookieInputBytes)
			fmt.Fprintln(a.stdout)
		} else {
			raw, err = io.ReadAll(io.LimitReader(a.stdin, maxCookieInputBytes+1))
			if err == nil && len(raw) > maxCookieInputBytes {
				return errors.New("Cookie 输入过大")
			}
		}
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
		return err
	}
	defer f.Close()
	if clear {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Fprintln(a.stdout, "已清理 Cookie")
		return nil
	}
	s := a.newSession(cs)
	defer s.CloseIdleConnections()
	if _, err = s.query(ctx, listURL, url.Values{"pageSize": {"1"}, "pageNumber": {"1"}}); err != nil {
		return fmt.Errorf("Cookie 校验失败，未覆盖本地文件: %w", err)
	}
	saved := s.jar().snapshot()
	if err = saveJSON(path, saved); err == nil {
		fmt.Fprintf(a.stdout, "已验证并保存 %d 个 Cookie\n", len(saved))
	}
	return err
}
