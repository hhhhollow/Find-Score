package main

import (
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
	"time"

	"golang.org/x/term"
)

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
		var m map[string]string
		if json.Unmarshal([]byte(raw), &m) != nil {
			return nil, errCookie
		}
		for k, v := range m {
			entries = append(entries, cookie{k, v, jwHost, "/", true})
		}
	case importing:
		for _, part := range strings.Split(raw, ";") {
			if k, v, ok := strings.Cut(part, "="); ok {
				entries = append(entries, cookie{k, strings.TrimSpace(v), jwHost, "/", true})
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
		if !campus.MatchString(strings.TrimPrefix(c.Domain, ".")) || !strings.HasPrefix(c.Path, "/") || c.httpCookie().Valid() != nil {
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

func (c cookie) httpCookie() *http.Cookie {
	return &http.Cookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path, Secure: true}
}

type jar struct {
	*cookiejar.Jar
	entries []cookie
}

func newJar(cs []cookie) *jar {
	j, _ := cookiejar.New(nil)
	a := &jar{Jar: j}
	for _, c := range cs {
		u := &url.URL{Scheme: "https", Host: strings.TrimPrefix(c.Domain, "."), Path: c.Path}
		a.SetCookies(u, []*http.Cookie{c.httpCookie()})
	}
	return a
}

func (j *jar) SetCookies(u *url.URL, cs []*http.Cookie) {
	if !trusted(u) {
		return
	}
	host := strings.ToLower(u.Hostname())
	for _, c := range cs {
		domain := strings.ToLower(c.Domain)
		if domain == "" {
			domain = host
		}
		d := strings.TrimPrefix(domain, ".")
		if !campus.MatchString(d) || (host != d && !strings.HasSuffix(host, "."+d)) {
			continue
		}
		path := c.Path
		if !strings.HasPrefix(path, "/") {
			path = "/"
			if i := strings.LastIndex(u.Path, "/"); i > 0 {
				path = u.Path[:i]
			}
		}
		c.Secure = true
		j.Jar.SetCookies(u, []*http.Cookie{c})
		j.entries = slices.DeleteFunc(j.entries, func(v cookie) bool {
			return v.Name == c.Name && strings.TrimPrefix(v.Domain, ".") == d && v.Path == path
		})
		if c.MaxAge < 0 || c.MaxAge == 0 && !c.Expires.IsZero() && !c.Expires.After(time.Now()) {
			continue
		}
		j.entries = append(j.entries, cookie{c.Name, c.Value, domain, path, true})
	}
}

func (j *jar) value(name string) string {
	for i := len(j.entries) - 1; i >= 0; i-- {
		if j.entries[i].Name == name {
			return j.entries[i].Value
		}
	}
	return ""
}

func manageCookie(importing, clear bool) error {
	if !importing && !clear {
		raw, err := os.ReadFile(cookieFile)
		if os.IsNotExist(err) {
			fmt.Println("尚未创建 Cookie 文件")
			return nil
		}
		if err != nil {
			return err
		}
		cs, err := parseCookies(string(raw), false)
		if err != nil {
			return err
		}
		info, err := os.Stat(cookieFile)
		if err != nil {
			return err
		}
		var names []string
		for _, c := range cs {
			names = append(names, c.Name)
		}
		fmt.Printf("最后更新: %s\n包含项 (%d): %s\n关键凭据: _WEU=%t, GS_SESSIONID=%t\n", info.ModTime().Format(time.DateTime), len(cs), strings.Join(names, ", "), slices.Contains(names, "_WEU"), slices.Contains(names, "GS_SESSIONID"))
		return nil
	}
	var cs []cookie
	if importing {
		var raw []byte
		var err error
		if term.IsTerminal(0) {
			fmt.Println("粘贴 Cookie 后回车（隐藏输入）")
			raw, err = term.ReadPassword(0)
		} else {
			raw, err = io.ReadAll(os.Stdin)
		}
		if err != nil {
			return err
		}
		cs, err = parseCookies(string(raw), true)
		if err != nil {
			return err
		}
	}
	f, err := lock(15 * time.Second)
	if err != nil {
		return err
	}
	defer f.Close()
	if clear {
		if err := os.Remove(cookieFile); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Println("已清理 Cookie")
		return nil
	}
	s := newSession(cs)
	defer s.CloseIdleConnections()
	if _, err = s.query(listURL, url.Values{"pageSize": {"1"}, "pageNumber": {"1"}}); err != nil {
		return fmt.Errorf("Cookie 校验失败，未覆盖本地文件: %w", err)
	}
	if err = saveJSON(cookieFile, cs); err == nil {
		fmt.Printf("已验证并保存 %d 个 Cookie\n", len(cs))
	}
	return err
}
