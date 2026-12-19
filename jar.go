package main

import (
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var campus = regexp.MustCompile(`^([a-z0-9-]+\.)*bistu\.edu\.cn$`)

func trusted(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.User == nil && (u.Port() == "" || u.Port() == "443") && campus.MatchString(strings.ToLower(u.Hostname()))
}

func (c cookie) httpCookie() *http.Cookie {
	return &http.Cookie{Name: c.Name, Value: c.Value, Quoted: c.Quoted, Domain: c.Domain, Path: c.Path, Secure: true}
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
		expiry, ok := c.expiry()
		if ok && !expiry.After(now) {
			continue
		}
		hc := c.httpCookie()
		hc.Expires = expiry
		if !strings.HasPrefix(c.Domain, ".") {
			hc.Domain = "" // Host-only cookie.
		}
		u := &url.URL{Scheme: "https", Host: strings.TrimPrefix(c.Domain, "."), Path: c.Path}
		a.SetCookies(u, []*http.Cookie{hc})
	}
	a.markClean()
	return a
}

func (j *jar) Cookies(u *url.URL) []*http.Cookie {
	if !trusted(u) {
		return nil
	}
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
	now := time.Now()
	for _, c := range cs {
		cc := *c
		d, storedDomain := host, host
		if cc.Domain != "" {
			d = strings.TrimPrefix(strings.ToLower(cc.Domain), ".")
			if !campus.MatchString(d) || (host != d && !strings.HasSuffix(host, "."+d)) {
				continue
			}
			storedDomain = "." + d
			cc.Domain = storedDomain
		}
		if !strings.HasPrefix(cc.Path, "/") {
			cc.Path = "/"
			if i := strings.LastIndex(u.Path, "/"); i > 0 {
				cc.Path = u.Path[:i]
			}
		}
		cc.Secure = true
		if cc.Valid() != nil {
			continue
		}
		if cc.MaxAge > 0 {
			// Use the same absolute deadline in the HTTP jar and on disk.
			seconds := min(int64(cc.MaxAge), maxCookieUnix-now.Unix())
			cc.Expires = time.Unix(now.Unix()+seconds, int64(now.Nanosecond())).UTC()
			cc.MaxAge = 0
		}
		j.inner.SetCookies(u, []*http.Cookie{&cc})
		idx := slices.IndexFunc(j.entries, func(v cookie) bool {
			return v.Name == cc.Name && strings.TrimPrefix(v.Domain, ".") == d && v.Path == cc.Path
		})
		if cc.MaxAge < 0 || !cc.Expires.IsZero() && !cc.Expires.After(now) {
			if idx >= 0 {
				j.entries = slices.Delete(j.entries, idx, idx+1)
				j.dirty = true
			}
			continue
		}
		next := cookie{Name: cc.Name, Value: cc.Value, Quoted: cc.Quoted, Domain: storedDomain, Path: cc.Path, Secure: true}
		if !cc.Expires.IsZero() {
			next.Expires = cc.Expires.UTC().Format(time.RFC3339Nano)
		}
		if idx < 0 {
			j.entries = append(j.entries, next)
		} else if j.entries[idx] != next {
			j.entries[idx] = next
		} else {
			continue
		}
		j.dirty = true
	}
}

func (j *jar) value(name string) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	for _, c := range slices.Backward(j.entries) {
		if c.Name == name && !c.expired(now) {
			return c.Value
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
